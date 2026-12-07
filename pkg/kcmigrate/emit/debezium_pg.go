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

package emit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// The Debezium Postgres pipeline is always written in Debezium-compatible
// output mode: the builtin:postgres source with debezium.enabled, and the
// built-in debezium.encode processor on the Kafka destination, which writes
// the bytes Debezium's converters write. Rule data names what each key becomes
// (kinds below); this file holds the pieces that depend on several keys at
// once (the finisher).
//
// Invariants:
//   - A key that Debezium mode cannot reproduce exactly never reaches the
//     pipeline: its rule is unsupported and blocking, so the report says why.
//     Rule data decides this per value; no kind turns a refusal into a write.
//   - What cannot be known from the Kafka Connect config (the Debezium version)
//     is a variable the operator fills, never a guess, and a blocking
//     kc.setting_required note says so.
//   - The pipeline halts on the first failed record (window 1, threshold 0),
//     and Kafka producer acks are all: debezium.encode and the Kafka
//     destination refuse to start or to write otherwise.

// Kind and finisher names of the Debezium Postgres mapping.
const (
	// KindDebeziumEncoder writes a setting of the debezium.encode processor.
	// Arguments: name, value (a value mapped in rule data, never copied from
	// the Kafka Connect config).
	KindDebeziumEncoder = "debezium-encoder"
	// KindDebeziumDecimal writes the encoder's json.decimal.format for one
	// side's decimal.format, and refuses when the other side's differs: the
	// encoder has one setting for both. Arguments: side (key or value), value.
	KindDebeziumDecimal = "debezium-decimal"
	// FinishDebeziumPostgres writes the Debezium-mode settings no key sets and
	// assembles the debezium.encode processor.
	FinishDebeziumPostgres = "debezium-postgres"
)

// Encoder settings the finisher and the kinds agree on.
const (
	encDecimalFormat   = "json.decimal.format"
	encCompat          = "debezium.compat"
	encExtendedHeaders = "debezium.extended.headers.enabled"
	debeziumEncodeID   = "debezium-encode"
	debeziumEncodePlug = "debezium.encode"
)

// DebeziumPostgresResumeRule is the Rule of the class's kc.resume_unavailable
// note.
const DebeziumPostgresResumeRule = "debezium-postgres/notes/kc.resume_unavailable"

// The sides of a converter: Kafka Connect configures key.converter and
// value.converter separately.
const (
	sideKey   = "key"
	sideValue = "value"
	valTrue   = "true"
	valFalse  = "false"
)

// decimalFormatDefault is JsonConverter's decimal.format default.
const decimalFormatDefault = "BASE64"

// dbzState is what the Debezium Postgres kinds recorded, for the finisher.
type dbzState struct {
	encoder map[string]dbzSetting // debezium.encode setting -> value and the key that wrote it
}

type dbzSetting struct {
	value string // literal text, before file escaping
	key   string
}

func (p *Plan) dbz() *dbzState {
	if p.dbzSt == nil {
		p.dbzSt = &dbzState{encoder: map[string]dbzSetting{}}
	}
	return p.dbzSt
}

// encoderPath is the JSON pointer of a debezium.encode setting. The encoder is
// the only processor of the destination connector of a source-scope plan (a
// source connector's transforms run on its source), so it is processor 0.
func (p *Plan) encoderPath(name string) (string, error) {
	idx, err := p.sides(SideDestination)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/pipelines/0/connectors/%d/processors/0/settings/%s", idx[0], escapePointer(name)), nil
}

// debeziumEncoder implements KindDebeziumEncoder.
func debeziumEncoder(p *Plan, d *rules.Decision) error {
	name, value := d.Emit.Args["name"], d.Emit.Args["value"]
	if name == "" || value == "" {
		return cerrors.Errorf("key %s: %s needs a name and a value", d.KV.Key, KindDebeziumEncoder)
	}
	return p.recordEncoder(d, name, value)
}

// recordEncoder records a debezium.encode setting for d. Two keys that map to
// the same setting with the same value are fine; with different values the
// second becomes a blocking kc.key_conflict entry.
func (p *Plan) recordEncoder(d *rules.Decision, name, value string) error {
	st := p.dbz()
	if prev, ok := st.encoder[name]; ok && prev.value != value {
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code:   kcmigrate.CodeKeyConflict.Reason(),
			Reason: d.KV.Key + " and " + prev.key + " both map to the debezium.encode setting " + name + " with different values; the encoder has one setting for both.",
			Fix:    "Give " + d.KV.Key + " and " + prev.key + " the same value in the Kafka Connect config, or keep this connector on Kafka Connect.",
		}
		return nil
	}
	path, err := p.encoderPath(name)
	if err != nil {
		return cerrors.Errorf("key %s: %w", d.KV.Key, err)
	}
	st.encoder[name] = dbzSetting{value: value, key: d.KV.Key}
	if d.Entry.Target == nil {
		d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path}
	}
	return nil
}

// debeziumDecimal implements KindDebeziumDecimal. Kafka Connect configures the
// key and the value converter separately; debezium.encode has one
// json.decimal.format. Writing it from one side while the other side's
// converter writes decimals the other way would change one of them, so a
// difference (an absent side is BASE64) blocks the key (invariant 6).
func debeziumDecimal(p *Plan, d *rules.Decision) error {
	side, value := d.Emit.Args["side"], d.Emit.Args["value"]
	if (side != sideKey && side != sideValue) || value == "" {
		return cerrors.Errorf("key %s: %s needs side key or value and a value", d.KV.Key, KindDebeziumDecimal)
	}
	other := sideKey
	if side == sideKey {
		other = sideValue
	}
	otherFormat := p.config[other+".converter.decimal.format"]
	if otherFormat == "" {
		otherFormat = decimalFormatDefault
	}
	// Invariant 6: the encoder has one decimal format for key and value
	// (TestDebeziumPostgres_DecimalFormatSidesMustAgree).
	if !strings.EqualFold(otherFormat, value) {
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code:   kcmigrate.CodeDebeziumModeRefused.Reason(),
			Reason: "key.converter.decimal.format and value.converter.decimal.format differ (an unset one is " + decimalFormatDefault + "); debezium.encode has one json.decimal.format for both, so one side would write decimals the other way.",
			Fix:    "Set the same decimal.format on the key and the value converter in the Kafka Connect config, or keep this connector on Kafka Connect.",
		}
		return nil
	}
	return p.recordEncoder(d, encDecimalFormat, value)
}

// debeziumPostgres is the finisher of the Debezium Postgres class. It writes
// the source settings Debezium mode needs whatever the config says, the
// variables for what the config cannot say, the destination's acks and the
// halting dead-letter queue, and the debezium.encode processor from what the
// keys recorded.
func debeziumPostgres(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	// Invariant 3: two migrated connectors on one database never share a slot
	// or a publication. Debezium connectors on one database have distinct
	// slot.name values and migrate drops them, so without these every pipeline
	// would get the connector's default names; the second to start would read
	// the first one's slot and publication, and lose or misroute its changes.
	// The names come from the connector name, not from Debezium's slot, so the
	// Debezium connector keeps its own position for the overlap handoff.
	name := replicationName(p.ID)
	for _, setting := range []string{"logrepl.slotName", "logrepl.publicationName"} {
		if _, _, err := p.Set(SideSource, setting, Literal(name), "(debezium-postgres)"); err != nil {
			return nil, cerrors.Errorf(FinishDebeziumPostgres+": %w", err)
		}
	}
	if p.hasTransforms() {
		return []kcmigrate.Note{outputShapeNote(), p.publicationNote()}, nil
	}
	notes := []kcmigrate.Note{resumeNote(), p.publicationNote()}
	for _, kv := range []struct{ name, value string }{
		{"debezium.enabled", valTrue},
		// Debezium mode has no snapshot (op r): the source starts at its own slot.
		{"snapshotMode", "never"},
		{"cdcMode", "logrepl"},
		// The encoder works from the source's descriptor, not from an extracted
		// Avro schema; the schemas would be extra registry traffic for nothing.
		{"sdk.schema.extract.key.enabled", valFalse},
		{"sdk.schema.extract.payload.enabled", valFalse},
	} {
		if _, _, err := p.Set(SideSource, kv.name, Literal(kv.value), "(debezium-postgres)"); err != nil {
			return nil, cerrors.Errorf(FinishDebeziumPostgres+": %w", err)
		}
	}
	if !p.hasConfig("topic.prefix") && !p.hasConfig("database.server.name") {
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishDebeziumPostgres + "/topic.prefix",
			Reason: "The connector requires topic.prefix, which has no upstream default, and the config does not set it; Kafka Connect rejects this config, so it is not the one the running connector uses. debezium.topic.prefix is required in Debezium mode.",
			Fix:    "Set topic.prefix to the value of the running connector (GET /connectors/<name>/config), then re-run.",
		})
	}

	// The Debezium version is not in the Kafka Connect config, so the output
	// boundary (debezium.compat) and Debezium 3.3's extended-header default
	// are the operator's to state. The same variable goes to the source and the
	// encoder, which must agree.
	compat := p.askVariable("DEBEZIUM_COMPAT", encCompat, originVersion)
	if _, _, err := p.Set(SideSource, encCompat, Ref(compat), "(debezium-postgres)"); err != nil {
		return nil, cerrors.Errorf(FinishDebeziumPostgres+": %w", err)
	}
	notes = append(notes, kcmigrate.Note{
		Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: FinishDebeziumPostgres + "/" + encCompat,
		Reason: "The Kafka Connect config does not say which Debezium version wrote the topics, and the Debezium output differs between versions (the source block of every event). The pipeline sets " + encCompat + " to ${" + compat + "} on the source and on debezium.encode instead of guessing.",
		Fix:    "Set " + compat + " to 2.6 for Debezium 2.6 up to 3.4, or 3.5 for Debezium 3.5 and later (see the Debezium-compatible output guide), in the environment (see secrets.env.template) and list it in --env.allow.",
	})
	st := p.dbz()
	enc := map[string]string{}
	for name, s := range st.encoder {
		enc[name] = Literal(s.value).String()
	}
	enc[encCompat] = Ref(compat).String()
	if _, ok := st.encoder[encExtendedHeaders]; !ok {
		ext := p.askVariable("DEBEZIUM_EXTENDED_HEADERS", encExtendedHeaders, originVersion)
		enc[encExtendedHeaders] = Ref(ext).String()
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: FinishDebeziumPostgres + "/" + encExtendedHeaders,
			Reason: "The config does not set extended.headers.enabled, whose default depends on the Debezium version (true from 3.3, false before), and the encoder writes the four __debezium.context.* headers only when it is true. The encoder sets " + encExtendedHeaders + " to ${" + ext + "} instead of guessing.",
			Fix:    "Set " + ext + " to true if the Debezium that wrote the topics is 3.3 or later, otherwise false, in the environment (see secrets.env.template) and list it in --env.allow.",
		})
	}
	// A converter the connector does not set is the worker's, or Kafka
	// Connect's default, and migrate cannot see which (kc.converter_unknown, or
	// the worker's own refusal). The encoder's default is Avro, which would
	// silently write another format wherever a Confluent registry is
	// configured, so the converter is a variable the operator answers instead.
	for _, side := range []string{sideKey, sideValue} {
		name := side + ".converter"
		if _, ok := st.encoder[name]; ok {
			continue
		}
		origin := originConverter
		if p.hasConfig(name) {
			origin = originRefusedConverter
		}
		env := p.askVariable(strings.ToUpper(side)+"_CONVERTER", name, origin)
		enc[name] = Ref(env).String()
		if p.hasConfig(name) {
			// The converter entry says why it is refused. The variable keeps a
			// refused converter from leaving the encoder on its Avro default if
			// the entry is accepted (invariant 6).
			continue
		}
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: FinishDebeziumPostgres + "/" + name,
			Reason: "The connector does not set " + name + ", so Kafka Connect used the worker's or its own default, which migrate cannot see. debezium.encode writes the Confluent AvroConverter's bytes unless told otherwise, so the encoder sets " + name + " to ${" + env + "} instead of leaving that default.",
			Fix:    "Set " + env + " to json for the JsonConverter or avro for the Confluent AvroConverter (avro needs `--schema-registry.type confluent` when you run Conduit), in the environment (see secrets.env.template) and list it in --env.allow, or pass the worker file with --worker.",
		})
	}
	idx, err := p.sides(SideDestination)
	if err != nil {
		return nil, cerrors.Errorf(FinishDebeziumPostgres+": %w", err)
	}
	dest := &p.connectors[idx[0]]
	if len(dest.Processors) != 0 {
		// The encoder must be processor 0 (the entries' config paths say so)
		// and the last processor on the path to the destination.
		return nil, cerrors.Errorf(FinishDebeziumPostgres+": the destination already has %d processors", len(dest.Processors))
	}
	dest.Processors = append(dest.Processors, ProcessorDef{ID: debeziumEncodeID, Plugin: debeziumEncodePlug, Settings: enc})

	notes = append(notes, p.debeziumDestination(dest)...)
	if p.dlq == nil || p.dlq.WindowSize != 1 || p.dlq.WindowNackThreshold != 0 {
		// Invariant 3 (TestDebeziumPostgres_HaltsOnFirstFailure): a failed event is never dead-lettered, which would break
		// per-key order for the consumers; debezium.encode refuses to start
		// otherwise.
		p.HaltOnFailure()
	}
	sort.SliceStable(notes, func(i, j int) bool { return notes[i].Rule < notes[j].Rule })
	return notes, nil
}

// debeziumDestination makes the Kafka destination write message plans with
// acks all, or reports that it cannot.
func (p *Plan) debeziumDestination(dest *connectorDef) []kcmigrate.Note {
	if v, ok := dest.Settings["acks"]; ok {
		if text, lit := LiteralText(v); !lit || !strings.EqualFold(text, "all") {
			// Invariant 3 (TestDebeziumPostgres_AcksNotAllBlocks): a message plan is acknowledged only after every
			// message is durable on all in-sync replicas.
			return []kcmigrate.Note{{
				Code: kcmigrate.CodeDeliverySemanticsDiffer.Reason(), Blocking: true, Rule: FinishDebeziumPostgres + "/acks",
				Reason: "The producer acks are not all, and the Kafka destination refuses to write a Debezium message plan without acks=all (KAFKA_ACKS_REQUIRED): the messages of one change keep their order in a partition only with acks=all.",
				Fix:    "Set producer.override.acks=all (or acks=-1) in the Kafka Connect config, or keep this connector on Kafka Connect.",
			}}
		}
		return nil
	}
	if dest.Settings == nil {
		dest.Settings = map[string]string{}
	}
	dest.Settings["acks"] = Literal("all").String()
	return nil
}

// Why a setting is a variable: the connector config does not hold it.
const (
	originVersion          = "Debezium version, not in the Kafka Connect config"
	originRefusedConverter = "converter migrate refused (see its entry); the encoder must not fall to its Avro default"
	originConverter        = "converter not set by the connector (a worker file or Kafka Connect's default decides it)"
)

// replicationName is the replication slot and publication name of a pipeline:
// "conduit_", the connector name lowercased with every run of characters
// outside [a-z0-9] as one underscore, and eight hex digits of the name's
// SHA-256, at most 63 bytes (Postgres's identifier limit). The hash keeps two
// names that sanitize alike ("a-b", "a_b") apart; the same name always gives
// the same result.
func replicationName(id string) string {
	const maxLen, prefix = 63, "conduit_"
	sum := sha256.Sum256([]byte(id))
	hash := hex.EncodeToString(sum[:4])
	slug := strings.Trim(nonIdentifier.ReplaceAllString(strings.ToLower(id), "_"), "_")
	if room := maxLen - len(prefix) - 1 - len(hash); len(slug) > room {
		slug = strings.TrimRight(slug[:room], "_")
	}
	if slug == "" {
		return prefix + hash
	}
	return prefix + slug + "_" + hash
}

var nonIdentifier = regexp.MustCompile(`[^a-z0-9]+`)

// askVariable claims the environment variable for a setting the Kafka Connect
// config cannot state, and lists it for secrets.env.template.
func (p *Plan) askVariable(suffix, setting, origin string) string {
	env := p.envs.claim(strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_"+suffix), "_"), "_"), p.ID+"\x00debezium "+suffix)
	p.secrets = append(p.secrets, Secret{Env: env, Connector: p.ID, Key: setting, Origin: origin})
	return env
}

// hasTransforms reports whether the connector sets single message transforms,
// as rules.HasTransforms does for the rules (the plan holds the last value of
// each key).
func (p *Plan) hasTransforms() bool { return strings.TrimSpace(p.config["transforms"]) != "" }

// outputShapeNote is the blocking note of a connector with transforms: its
// pipeline is the OpenCDC one, because Debezium-compatible output cannot apply
// them (#3682: the mode exists; it just does not combine with transforms).
func outputShapeNote() kcmigrate.Note {
	return kcmigrate.Note{
		Code: kcmigrate.CodeOutputShapeDiffers.Reason(), Blocking: true, Rule: "debezium-postgres/notes/" + kcmigrate.CodeOutputShapeDiffers.Reason(),
		Reason: "This connector sets single message transforms, which migrate translates to processors that run on OpenCDC records. Debezium-compatible output (debezium.enabled on builtin:postgres and the debezium.encode processor) writes the final bytes from the source's schema descriptor and cannot apply them, so the pipeline emits OpenCDC-shaped records, not the Debezium envelope (before/after structs, source, op, ts_ms) or its topic naming. Consumers of the Debezium envelope break, and the transforms' own result (an unwrapped row, a renamed field) is not the Debezium envelope either.",
		Fix:    "Remove the transforms from the Kafka Connect config to get the Debezium-mode pipeline, keep this connector on Kafka Connect, or accept the difference with --accept-gaps.",
	}
}

// resumeNote is the blocking note that the Debezium-mode pipeline has no
// start position of Debezium's.
func resumeNote() kcmigrate.Note {
	return kcmigrate.Note{
		Code: kcmigrate.CodeResumeUnavailable.Reason(), Blocking: true, Rule: DebeziumPostgresResumeRule,
		Reason: "Debezium mode has no snapshot, and migrate does not write a pipeline that resumes from Debezium's committed offset, so the pipeline starts at the consistent point of its own new replication slot. Changes committed between the last event Debezium delivered and that point are in neither topic if Debezium is stopped before the pipeline has started.",
		Fix:    "Start the pipeline while the Kafka Connect connector still runs, wait until Debezium's committed offset has passed the new slot's consistent point, then stop the connector (the overlap handoff, docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md); changes committed in the overlap reach the topics twice. Or keep this connector on Kafka Connect.",
	}
}

// DebeziumPostgresPublicationRule is the Rule of the class's
// kc.publication_unverified note.
const DebeziumPostgresPublicationRule = "debezium-postgres/notes/kc.publication_unverified"

// publicationNote is the blocking note that migrate cannot read the publication
// Debezium streams, which may restrict columns or rows (Postgres 15 and later),
// where the pipeline's own publication covers whole tables (invariant 6).
func (p *Plan) publicationNote() kcmigrate.Note {
	name := p.config["publication.name"]
	if name == "" {
		name = "dbz_publication"
	}
	return kcmigrate.Note{
		Code: kcmigrate.CodePublicationUnverified.Reason(), Blocking: true, Rule: DebeziumPostgresPublicationRule,
		Reason: "Debezium streams the publication " + name + ", which may restrict columns (a column list) or rows (a row filter) since Postgres 15, and pgoutput applies that before Conduit sees a row. The pipeline gets its own publication over whole tables, which would not restrict them, so it could publish columns or rows Debezium never wrote. migrate reads no database, so it cannot tell.",
		Fix:    "Run the cutover, which reads the publication and refuses a column list or a row filter (migrate.kafka_connect.debezium_publication_restricted), or check pg_publication_tables (attnames, rowfilter) yourself and name this code with --accept-gap-code kc.publication_unverified.",
	}
}

func (p *Plan) hasConfig(key string) bool {
	_, ok := p.config[key]
	return ok
}

// checkDebeziumActions checks the arguments of the Debezium Postgres kinds, so
// rule data with a missing argument fails the build and not a run.
func checkDebeziumActions(r rules.ActionRef) []error {
	a := r.Action
	var errs []error
	switch a.Kind {
	case KindDebeziumEncoder:
		if a.Args["name"] == "" || a.Args["value"] == "" {
			errs = append(errs, cerrors.Errorf("%s: key %s: %s needs a name and a value", r.File, r.Key, a.Kind))
		}
	case KindDebeziumDecimal:
		if (a.Args["side"] != sideKey && a.Args["side"] != sideValue) || a.Args["value"] == "" {
			errs = append(errs, cerrors.Errorf("%s: key %s: %s needs side key or value and a value", r.File, r.Key, a.Kind))
		}
	}
	return errs
}
