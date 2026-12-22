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
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"golang.org/x/mod/semver"
)

// Finisher is a class-level action run once per pipeline after every key
// and worker setting is applied, for a setting that depends on several keys
// and their upstream defaults (Plan.Config holds the connector's values).
// It returns connector-level notes for what it could not write.
type Finisher func(p *Plan, a rules.Action) ([]kcmigrate.Note, error)

// Finisher names.
const (
	// FinishMM2Topic names the MirrorMaker topic-naming finisher.
	FinishMM2Topic = "mm2-topic"
	// FinishDefault writes a setting no key set, for an upstream default
	// that Conduit's default differs from. Arguments: side, name, value.
	FinishDefault = "default-setting"
	// FinishMM2Offsets names the finisher of MirrorMaker's
	// kc.offsets_not_migrated note, which says where the pipeline starts.
	FinishMM2Offsets = "mm2-offsets"
	// FinishRequireKey blocks when the connector config lacks a key the
	// upstream connector requires (no default). Argument: key.
	FinishRequireKey = "require-key"
	// FinishSinkConsumer writes the consumer group and start position of
	// Kafka Connect's own consumer of a sink connector, where no key or
	// worker setting does: group.id=connect-<name> and
	// auto.offset.reset=earliest (Worker.baseConsumerConfigs). Takes no
	// arguments.
	FinishSinkConsumer = "sink-consumer-defaults"
	// FinishKafkaMirror writes the Kafka mirror settings of a Kafka-to-Kafka
	// pipeline (emitMirrorMetadata on the source, mirror on the destination) when
	// the destination plugin carries the protections that make them safe to
	// write, and otherwise says that partition, headers and timestamp are not
	// preserved. Takes no arguments.
	FinishKafkaMirror = "kafka-mirror"
	// FinishPGURL names the finisher that assembles the Postgres connection
	// URL from the parts the pg-url kind recorded (host, port, user,
	// password, dbname and the ssl* parts), into the source's url setting.
	FinishPGURL = "pg-url"
)

var finishers = map[string]Finisher{
	FinishKafkaMirror: kafkaMirror,
	FinishMM2Topic:    mm2Topic,
	FinishDefault:     defaultSetting,
	FinishMM2Offsets:  mm2Offsets,
	FinishRequireKey:  requireKey,
	FinishPGURL:       pgURL,
	FinishMySQL:       mysqlPipeline,
	FinishJDBCSink:    sinkPipeline,
	FinishESSink:      esSink,
	FinishJDBCSource:  jdbcSourcePipeline,

	FinishDebeziumPostgres: debeziumPostgres,

	FinishSinkConsumer: sinkConsumerDefaults,
}

// requireKey returns a blocking kc.key_required note when the config does
// not set the key: the upstream connector has no default for it, so Kafka
// Connect rejects the config, and nothing migrate writes could stand for
// the value the running connector uses.
func requireKey(p *Plan, a rules.Action) ([]kcmigrate.Note, error) {
	key := a.Args["key"]
	if key == "" {
		return nil, cerrors.Errorf(FinishRequireKey + " needs a key")
	}
	if _, ok := p.config[key]; ok {
		return nil, nil
	}
	return []kcmigrate.Note{{
		Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishRequireKey + "/" + key,
		Reason: "The connector requires " + key + ", which has no upstream default, and the config does not set it; Kafka Connect rejects this config, so it is not the one the running connector uses.",
		Fix:    "Set " + key + " to the value of the running connector (GET /connectors/<name>/config), then re-run.",
	}}, nil
}

// mm2Offsets returns the blocking kc.offsets_not_migrated note. MirrorMaker
// resumes every partition from the offsets Kafka Connect stored, which
// migrate does not carry over, so the note states the start position the
// pipeline was actually written with. Run it after every finisher that may
// write readFromBeginning.
func mm2Offsets(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	const head = "MirrorMaker resumes every partition from the offsets Kafka Connect stored for it, and reads a partition with none from the beginning unless auto.offset.reset says otherwise. migrate does not carry the stored offsets over. "
	var start string
	src := p.connector(SideSource)
	switch v, ok := src.Settings["readFromBeginning"]; {
	case ok && v == tlsOn:
		start = "The pipeline reads every partition from the beginning (readFromBeginning: true), so the records MirrorMaker already copied are copied again."
	case ok && v == "false":
		start = "The pipeline starts every partition at the end (readFromBeginning: false, from auto.offset.reset=latest), so the records written before it starts are skipped."
	default:
		start = "readFromBeginning is not written (a blocked auto.offset.reset owns it), so the Kafka source's default applies: it starts every partition at the end, and the records written before it starts are skipped."
	}
	return []kcmigrate.Note{{
		Code: kcmigrate.CodeOffsetsNotMigrated.Reason(), Blocking: true, Rule: FinishMM2Offsets,
		Reason: head + start,
		Fix:    "Stop the MirrorMaker connector before starting the pipeline, and accept the re-copied or skipped records with --accept-gaps, which records kc.offsets_not_migrated in acceptedGaps.",
	}}, nil
}

// Settings of the builtin:kafka source the sink-consumer-defaults finisher
// writes. A test resolves them against the plugin's specification.
const (
	settingGroupID           = "groupID"
	settingReadFromBeginning = "readFromBeginning"
)

// SinkConsumerSettings lists the builtin:kafka source settings the
// sink-consumer-defaults finisher writes.
func SinkConsumerSettings() []string {
	return []string{settingGroupID, settingReadFromBeginning}
}

// sinkConsumerGroup is the consumer group Kafka Connect gives a sink
// connector's consumer unless the worker's consumer.group.id or the
// connector's consumer.override.group.id replaces it
// (SinkUtils.consumerGroupId, Apache Kafka 4.2.0).
func sinkConsumerGroup(connector string) string { return "connect-" + connector }

// sinkConsumerDefaults carries Kafka Connect's own consumer defaults into a
// sink's Kafka source. Kafka Connect reads a sink's topics in the group
// connect-<name> and starts a partition with no committed offset at the
// beginning (auto.offset.reset=earliest); the Kafka source defaults to a new
// random group and to the end of each partition. Left alone, a migrated sink
// would ignore the offsets the sink committed and skip every record written
// before the pipeline starts.
//
// Invariant 3: a migrated sink resumes from the group's committed offsets
// and, for a partition without one, from the beginning; it never starts at
// the end because a default differs.
//
// The defaults are written below every worker and connector layer, so a
// setting a key or the worker file set, or a blocked key claimed, is left
// as it is. It returns a note for each default it wrote (kc.default_differs,
// since the absent key has no entry to carry the difference) and the
// cutover note, which holds whichever way the group was chosen.
func sinkConsumerDefaults(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	idx, err := p.sides(SideConsumer)
	if err != nil {
		return nil, cerrors.Errorf(FinishSinkConsumer+": %w", err)
	}
	group := sinkConsumerGroup(p.ID)
	var notes []kcmigrate.Note
	p.origin, p.layer = OriginConnector, LayerFallback
	for _, d := range []struct{ name, value, key, reason string }{
		{
			settingGroupID, group, "(default consumer group.id)",
			"Kafka Connect reads a sink's topics in the consumer group connect-<name>, and the Kafka source defaults to a new random group. groupID is set to " + group + ", so the pipeline resumes from the offsets the Kafka Connect sink committed to that group.",
		},
		{
			settingReadFromBeginning, "true", "(default consumer auto.offset.reset)",
			"Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it.",
		},
	} {
		_, overriddenBy, err := p.Set(SideConsumer, d.name, Literal(d.value), d.key)
		if err != nil {
			return nil, cerrors.Errorf(FinishSinkConsumer+": %w", err)
		}
		if overriddenBy != "" {
			continue // a key or the worker decided it; its entry says how
		}
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeDefaultDiffers.Reason(), Rule: FinishSinkConsumer + "/" + d.name,
			Reason: d.reason,
		})
	}
	// Read back what the pipeline has: the group may come from a key.
	written, ok := p.connectors[idx[0]].Settings[settingGroupID]
	if !ok {
		return notes, nil // a blocked key owns groupID; its entry blocks the pipeline
	}
	// The setting holds file text, where a "$" of the group is "$$"; the
	// report names the group itself.
	actual, literal := LiteralText(written)
	if !literal {
		actual = written // a variable: the report names it, and the operator knows its value
	}
	return append(notes, kcmigrate.Note{
		Code: kcmigrate.CodeConsumerGroupShared.Reason(), Rule: FinishSinkConsumer + "/cutover",
		Reason: "The pipeline's Kafka source reads in the consumer group " + actual + ", the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice.",
		Fix:    "Stop the Kafka Connect connector (PUT /connectors/<name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group " + shellQuote(actual) + " lists no members, then start the pipeline.",
	}), nil
}

// pgURL assembles the Postgres connection URL from the parts the pg-url kind
// recorded (see pgURLPart) and writes it to the source's url setting. It
// writes nothing when no part was recorded, so the required-settings check
// reports the missing url as kc.setting_required. When a part is a variable
// (a secret or a config-provider reference), the whole url is one variable
// (see writeConnectionVariable): a variable is never substituted into one
// part, and the url carries no plaintext secret.
//
// When the only recorded part is search_path (table.include.list translated,
// no database.* key), no url is written and the required-settings check makes
// it a variable. The search_path the tables depend on would then be lost
// when the user fills the variable, so a blocking note carries it.
func pgURL(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	if len(p.pgURL) == 0 && len(p.pgURLVar) == 0 {
		return nil, nil
	}
	var parts []Value
	var shape []string
	var unknown []connPart
	connection := false // a part other than search_path names the server
	for _, name := range pgURLParts {
		if u, ok := p.pgURLVar[name]; ok {
			// Invariant 6: never substitute a variable into one part.
			shape = append(shape, name+"={"+u.key+"}")
			unknown = append(unknown, u)
			connection = connection || name != pgURLSearchPath
			continue
		}
		if v := p.pgURL[name]; v != "" {
			q, err := dsnQuote(v)
			if err != nil {
				// Fail closed: the part cannot be written exactly, so no url
				// is written and the pipeline is blocked (invariant 6).
				return []kcmigrate.Note{{
					Code: kcmigrate.CodeKeyUnsupported.Reason(), Blocking: true, Rule: FinishPGURL + "/" + name,
					Reason: "The " + name + " part of the connection string cannot be written exactly: " + err.Error() + ".",
					Fix:    "Fix the value in the Kafka Connect config, then re-run.",
				}}, nil
			}
			// The shape is the literal text the operator writes into the
			// variable; the file text escapes a '$' as "$$" (Literal).
			parts = append(parts, Literal(name+"="+q))
			shape = append(shape, name+"="+q)
			connection = connection || name != pgURLSearchPath
		}
	}
	if !connection {
		// search_path alone is no connection string: libpq would default
		// every other part. The required-settings check reports url.
		if sp := p.pgURL[pgURLSearchPath]; sp != "" {
			return []kcmigrate.Note{{
				Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: FinishPGURL + "/" + pgURLSearchPath,
				Reason: "table.include.list became bare table names that resolve only with search_path=" + sp + ", but no database.* key gives the connection string, so url is a variable. A url without search_path=" + sp + " reads same-name tables through the server's search_path instead.",
				Fix:    "Set the source url with search_path=" + sp + " in it (\"search_path=" + sp + "\" in key=value form, \"&search_path=" + sp + "\" in URL form), or add the database.* keys to the Kafka Connect config and re-run.",
			}}, nil
		}
		return nil, nil
	}
	if len(unknown) > 0 {
		return p.writeConnectionVariable(connString{
			side: SideSource, setting: "url", key: "(pg-url)", rule: FinishPGURL,
			shape: strings.Join(shape, " "), encoding: encodingPGKeyValue, unknown: unknown,
		})
	}
	connStr := Join(parts, " ")
	if n := p.refuseUnwritablePart(SideSource, "url", FinishPGURL, connStr); n != nil {
		return n, nil
	}
	if _, _, err := p.Set(SideSource, "url", connStr, "(pg-url)"); err != nil {
		return nil, cerrors.Errorf(FinishPGURL+": %w", err)
	}
	return nil, nil
}

// dsnQuote returns v as a libpq keyword/value connection string value
// (PostgreSQL docs, "Connection Strings", keyword/value form). An unquoted
// value ends at the first whitespace character, so a value with whitespace,
// or one that is empty, is single-quoted; inside quotes a backslash and a
// single quote are escaped with a backslash. A value with '=' is quoted too:
// libpq reads it unquoted, but nothing is gained by leaving it to a parser's
// leniency. Whitespace is every character libpq and pgx treat as a separator
// (space, \t, \n, \r, \v, \f), not only space and tab: a value with a line break
// is otherwise a way to end its own part and start another (a database name
// "shop\nhost=attacker.example").
//
// A value that no quoting represents (a NUL byte, which ends a C string, or
// invalid UTF-8) returns an error; it is never truncated or altered.
func dsnQuote(v string) (string, error) {
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
		return "", cerrors.New("value has a NUL byte or invalid UTF-8, which a connection string cannot hold")
	}
	if v != "" && !strings.ContainsAny(v, dsnSpecial) {
		return v, nil
	}
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `'`, `\'`)
	return "'" + v + "'", nil
}

// dsnSpecial is every character that makes a keyword/value value need quotes.
const dsnSpecial = " \t\n\r\v\f'\\="

// defaultSetting writes value to setting name of side unless a key, the
// worker or a blocked key owns it: the upstream connector's own default,
// where Conduit's differs (MirrorMaker reads a partition with no stored
// offset from the beginning; the Kafka source starts at the end).
//
// The default is written at the lowest layer, through Plan.Set, which refuses
// when any layer owns the setting, a blocked key's claim included. A blocked
// key leaves its setting unset (claimAll), so "unset" cannot tell a setting
// nobody wrote from one a blocked key owns; the layer check can (#3239).
// Invariant 3: a blocked key's start position is never replaced by a default
// the key says is unknown, which --accept-gaps would otherwise start.
func defaultSetting(p *Plan, a rules.Action) ([]kcmigrate.Note, error) {
	side, name, value := a.Args["side"], a.Args["name"], a.Args["value"]
	if name == "" || value == "" {
		return nil, cerrors.Errorf(FinishDefault + " needs a name and a value")
	}
	if _, err := p.sides(side); err != nil {
		return nil, cerrors.Errorf(FinishDefault+": %w", err)
	}
	p.origin, p.layer = OriginConnector, LayerFallback
	if _, _, err := p.Set(side, name, Literal(value), "(default "+side+" "+name+")"); err != nil {
		return nil, cerrors.Errorf(FinishDefault+": %w", err)
	}
	return nil, nil
}

// SetConfig gives the plan the connector's config, the last value of each
// key, for finishers. Values are only read by finishers, never copied into
// a report.
func (p *Plan) SetConfig(kvs []kcmigrate.KV) {
	p.config = map[string]string{}
	for _, kv := range kvs {
		p.config[kv.Key] = strings.TrimSpace(kv.Value.Reveal())
	}
	p.selectDialectSource()
}

// selectDialectSource picks the source plugin of a class that has one per
// database (the JDBC source) from connection.url. A url naming another
// database keeps the default plugin; its entry and the finisher's note say no
// source is configured. Call it before any key is applied.
func (p *Plan) selectDialectSource() {
	if p.dialectPlugins == nil {
		return
	}
	if d, ok := JDBCDialect(p.config["connection.url"]); ok {
		if c := p.connector(SideSource); c != nil && p.dialectPlugins[d] != "" {
			c.Plugin = p.dialectPlugins[d]
		}
	}
}

// OpaqueSourceShape reports whether the source's records are not shaped the
// way the plugin's native change capture shapes them: a JDBC source's SMTs run
// over flat rows, while the plugin emits OpenCDC change records, so a
// transform that reads or reshapes fields must refuse.
func (p *Plan) OpaqueSourceShape() bool { return p.dialectPlugins != nil }

// Finish runs the class's finish actions.
func Finish(p *Plan, actions []rules.Action) ([]kcmigrate.Note, error) {
	var notes []kcmigrate.Note
	for _, a := range actions {
		f, ok := finishers[a.Kind]
		if !ok {
			return nil, cerrors.Errorf("unknown finish kind %q", a.Kind)
		}
		p.origin, p.layer = OriginConnector, LayerConnector
		n, err := f(p, a)
		if err != nil {
			return nil, err
		}
		notes = append(notes, n...)
	}
	return notes, nil
}

// FinishKinds returns the registered finisher names, sorted.
func FinishKinds() []string {
	out := make([]string, 0, len(finishers))
	for k := range finishers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

const collectionTemplate = `{{ index .Metadata "opencdc.collection" }}`

// MirrorMaker 2 replication policies (connect/mirror-client, Apache Kafka
// 4.2.0) and their defaults (MirrorClientConfig, MirrorConnectorConfig).
const (
	mm2DefaultPolicy  = "org.apache.kafka.connect.mirror.DefaultReplicationPolicy"
	mm2IdentityPolicy = "org.apache.kafka.connect.mirror.IdentityReplicationPolicy"
	mm2DefaultSep     = "."
)

// mm2Topic writes the destination topic template that reproduces the
// replication policy's remote topic name: DefaultReplicationPolicy names a
// topic <source.cluster.alias><separator><topic>, IdentityReplicationPolicy
// keeps the name. The Kafka source sets opencdc.collection to the source
// topic. Any other policy is blocking on its own entry, so nothing is
// written for it here.
func mm2Topic(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	policy := valueOr(p.config, "replication.policy.class", mm2DefaultPolicy)
	var tmpl string
	switch policy {
	case mm2IdentityPolicy, "IdentityReplicationPolicy":
		tmpl = collectionTemplate
	case mm2DefaultPolicy, "DefaultReplicationPolicy":
		alias, ok := p.config["source.cluster.alias"]
		if !ok {
			return nil, nil // required, no default: the require-key note blocks; no prefix is guessed
		}
		prefix := alias + valueOr(p.config, "replication.policy.separator", mm2DefaultSep)
		if strings.ContainsAny(prefix, "{}") {
			return []kcmigrate.Note{{
				Code: kcmigrate.CodeTopicNameUnsupported.Reason(), Blocking: true, Rule: FinishMM2Topic,
				Reason: "The source cluster alias or the replication separator contains '{' or '}', which cannot be written into a topic template.",
				Fix:    "Set the destination topic on the pipeline by hand.",
			}}, nil
		}
		tmpl = prefix + collectionTemplate
	default:
		return nil, nil
	}
	if _, _, err := p.Set(SideDestination, "topic", Literal(tmpl), "replication.policy"); err != nil {
		return nil, cerrors.Errorf(FinishMM2Topic+": %w", err)
	}
	return nil, nil
}

// requiredFix suggests --worker only where the worker file can hold the
// value: the brokers of Kafka Connect's own client. Nothing in a worker
// file names a sink's topics or a MirrorMaker source cluster.
func requiredFix(p *Plan, side, name, env string) string {
	fix := fmt.Sprintf("Set %s in the environment (see secrets.env.template)", env)
	if name == "servers" && side == p.connectSide() {
		return fix + ", or pass the worker file with --worker if it holds bootstrap.servers."
	}
	return fix + "."
}

const layerRequired = 100

func valueOr(cfg map[string]string, key, def string) string {
	if v, ok := cfg[key]; ok {
		return v
	}
	return def
}

// Required lists the settings a plugin requires for a role ("source" or
// "destination"), from its specification.
type Required func(plugin, role string) []string

// RequireSettings writes a variable for every setting a side's plugin
// requires that nothing set, and returns one blocking kc.setting_required
// note per setting: the pipeline would not start without it, and no Kafka
// Connect key says what it should be (MirrorMaker's records go to the
// worker's cluster, for example, so without --worker the destination's
// servers are unknown).
func RequireSettings(p *Plan, required Required) []kcmigrate.Note {
	var notes []kcmigrate.Note
	for _, side := range []string{SideSource, SideDestination} {
		c := p.connector(side)
		if c == nil {
			continue
		}
		for _, name := range required(c.Plugin, side) {
			if _, ok := c.Settings[name]; ok {
				continue
			}
			env := p.envs.claim(strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_"+side+"_"+name), "_"), "_"), p.ID+"\x00required "+side+" "+name)
			// Above every layer, so a setting a blocked key claims (and
			// left unset) still gets its variable; it writes only unset
			// settings, so it never replaces a value.
			p.origin, p.layer = OriginConnector, layerRequired
			if _, _, err := p.Set(side, name, Ref(env), "(required "+side+" "+name+")"); err != nil {
				continue // cannot happen: the setting is unset
			}
			p.secrets = append(p.secrets, Secret{Env: env, Connector: p.ID, Key: name, Origin: fmt.Sprintf("required by %s (%s)", c.Plugin, side)})
			notes = append(notes, kcmigrate.Note{
				Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: "required/" + side + "/" + name,
				Reason: fmt.Sprintf("The %s %s requires %s, and no key of the Kafka Connect config sets it; the pipeline references ${%s} instead.", c.Plugin, side, name, env),
				Fix:    requiredFix(p, side, name, env),
			})
		}
	}
	return notes
}

// SetDeclares gives the plan what the plugins' specifications declare. Nil
// means nothing is known, which finishers treat as "not declared".
func (p *Plan) SetDeclares(d Declares) { p.declares = d }

// Binary describes the Conduit binary that runs the migration.
type Binary struct {
	// ConduitVersion is the version of that binary.
	ConduitVersion string
	// ConnectorVersion returns the version of a built-in connector compiled into
	// it, or "" when it is not known (a standalone plugin, an unknown name). Nil
	// means nothing is known.
	ConnectorVersion func(plugin string) string
}

// SetBinary tells the plan which binary runs the migration.
func (p *Plan) SetBinary(b Binary) { p.binary = b }

// Declares reports whether a plugin's source or destination declares a setting,
// from its specification.
type Declares func(plugin, role, name string) bool

// Settings of the builtin:kafka connector the kafka-mirror finisher writes or
// reads. A test resolves them against the plugin's specification.
const (
	settingEmitMirrorMetadata = "emitMirrorMetadata"
	settingMirror             = "mirror"
	// settingRecoveryBound is the reserved setting Conduit fills with its
	// effective pipelines.error-recovery.max-same-record-retries. A destination
	// that declares it refuses mirror mode unless the value is 1 or more, so
	// declaring it is how a connector says that it carries both fail-closed
	// refusals the design requires (KAFKA_TOPIC_CONFIG_UNREADABLE and
	// KAFKA_MIRROR_RECOVERY_UNBOUNDED). It is the capability the finisher checks.
	settingRecoveryBound = "conduit.pipeline.maxSameRecordRetries"
)

// MinKafkaMirrorConnectorVersion is the first conduit-connector-kafka release
// that carries every mirror protection: the fail-closed refusals, the size
// checks, the refresh failure budget, the bounded enqueue and the recreated-topic
// detection. It equals .github/kafka-mirror-min-version.txt, which the release
// gate reads; a test keeps the two in step. Raise both in the PR that raises the
// connector pin.
const MinKafkaMirrorConnectorVersion = "v0.19.0"

// kafkaMirrorFirstRelease maps a conduit-connector-kafka version to the first
// Conduit release whose built-in Kafka connector is exactly that version. The
// migrated file pins builtin:kafka@<version> and Conduit resolves a builtin
// reference by exact version, so this is the lowest Conduit that can load the
// file. It is a fixed fact about published releases and never depends on the
// binary that ran the migration (a nightly or local build names no installable
// release, #3671). A connector version no release bundles yet has no entry.
//
// Add the entry in the PR that bumps the pin in go.mod: a test fails until the
// version go.mod pins has one. The release gate (.github/scripts/kafka_pin_gate.py)
// checks at the tag that the pin is at or above MinKafkaMirrorConnectorVersion,
// and .github/scripts/kafka_mirror_release_gate.py checks at the tag that this
// table has an entry for the pin and that the entry names a release at or before
// the tag (#3680). That script reads this literal: keep it a plain map of string
// literals.
var kafkaMirrorFirstRelease = map[string]string{
	// Bumped in go.mod by #3650 after v0.22.2 (which bundles v0.17.0); v0.23.0 is
	// the next release (docs/releases/v0.23.0.md).
	"v0.20.0": "v0.23.0",
	// Bumped in go.mod by #3703, also before v0.23.0 is cut.
	"v0.20.1": "v0.23.0",
	// Bumped in go.mod by #3784, also before v0.23.0 is cut.
	"v0.21.0": "v0.23.0",
	// Bumped in go.mod by the built-in connector bump of 2026-12-21, after
	// v0.23.0; v0.24.0 is the next release.
	"v0.21.1": "v0.24.0",
}

// mirrorMinConduit returns the minimum Conduit release for a file pinned to the
// given connector versions, or "" when a version has no recorded release. With
// two different versions, the later release is the floor.
func mirrorMinConduit(vers ...string) string {
	var floor string
	for _, v := range vers {
		r := kafkaMirrorFirstRelease[v]
		if r == "" {
			return ""
		}
		if floor == "" || semver.Compare(r, floor) > 0 {
			floor = r
		}
	}
	return floor
}

// AtLeastMirrorFloor reports whether v is a valid semantic version at or above
// MinKafkaMirrorConnectorVersion. A pre-release or pseudo-version of an earlier
// line sorts below it, so a development build of the connector writes nothing.
func AtLeastMirrorFloor(v string) bool {
	return semver.IsValid(v) && semver.Compare(v, MinKafkaMirrorConnectorVersion) >= 0
}

// KafkaMirrorSettings lists the builtin:kafka settings the kafka-mirror
// finisher writes, by side.
func KafkaMirrorSettings() map[string][]string {
	return map[string][]string{SideSource: {settingEmitMirrorMetadata}, SideDestination: {settingMirror}}
}

// kafkaMirror writes the Kafka mirror settings, or says why it does not.
//
// A MirrorMaker flow preserves partition, headers and timestamp, so a pipeline
// that does not is a different flow (kc.output_shape_differs, blocking). The
// connector can preserve them since v0.14.0, but mirror mode of the releases
// before the fail-closed refusals loses or duplicates records silently when a
// destination topic's retention is shorter than a record's age or recovery is
// unbounded. So the settings are written only when the Kafka destination of
// this binary declares the reserved recovery-bound setting, which only a release
// with both refusals does. Otherwise the output is what it always was.
func kafkaMirror(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	src, dst := p.connector(SideSource), p.connector(SideDestination)
	capable := p.declares != nil &&
		p.declares(dst.Plugin, SideDestination, settingRecoveryBound) &&
		p.declares(dst.Plugin, SideDestination, settingMirror) &&
		p.declares(src.Plugin, SideSource, settingEmitMirrorMetadata)
	var srcVer, dstVer string
	if capable && p.binary.ConnectorVersion != nil {
		srcVer, dstVer = p.binary.ConnectorVersion(src.Plugin), p.binary.ConnectorVersion(dst.Plugin)
	}
	// Fail closed: the settings are written only together with a pin to the
	// connector version this binary proved to carry the protections. A binary that
	// cannot name that version cannot make the pin, so it writes no mirror settings.
	//
	// Invariant 3: declaring the reserved key is necessary but not enough. The key
	// arrived with the first of the stacked connector PRs, so a release cut between
	// that merge and the last of them would declare it and still lack the size
	// checks, the refresh failure budget, the bounded enqueue and the recreated-topic
	// detection. The compiled connector must also be at or above the first release
	// that carries the whole stack, and an unparseable or pre-release version is
	// below it.
	capable = capable && srcVer != "" && dstVer != "" &&
		AtLeastMirrorFloor(srcVer) && AtLeastMirrorFloor(dstVer)
	if !capable {
		return []kcmigrate.Note{{
			// The rule name the class note carried, so that reports, corpus expectations and goldens
			// are unchanged while the connector has no mirror protections.
			Code: kcmigrate.CodeOutputShapeDiffers.Reason(), Blocking: true, Rule: "mirror-source/notes/kc.output_shape_differs",
			Reason: "Records keep their key, value and topic name (per the replication policy), but not their partition, headers or timestamp. This version does not write the Kafka mirror settings; the destination partitions by key and stamps the time of writing.",
			Fix:    "Keep this flow on MirrorMaker if consumers rely on partition numbers, headers or record timestamps, or accept the difference with --accept-gaps.",
		}}, nil
	}
	if _, _, err := p.Set(SideSource, settingEmitMirrorMetadata, Literal(tlsOn), "(kafka mirror "+SideSource+")"); err != nil {
		return nil, cerrors.Errorf(FinishKafkaMirror+": %w", err)
	}
	if _, _, err := p.Set(SideDestination, settingMirror, Literal(tlsOn), "(kafka mirror "+SideDestination+")"); err != nil {
		return nil, cerrors.Errorf(FinishKafkaMirror+": %w", err)
	}
	// Invariant 3: the file may be loaded into a Conduit other than the one that ran
	// this migration. An older built-in Kafka connector (v0.14 to v0.18.0) declares
	// "mirror" and would run it without the fail-closed refusals, so the plugin
	// reference is pinned to the version proved here. Conduit resolves a builtin
	// reference by exact version, so any other bundled version refuses the file
	// with plugin-not-found instead of substituting its own.
	src.pin, dst.pin = srcVer, dstVer
	return []kcmigrate.Note{{
		Code: kcmigrate.CodeMirrorRequirements.Reason(), Blocking: false, Rule: FinishKafkaMirror,
		Reason: "The pipeline writes the Kafka mirror settings (emitMirrorMetadata on the source, mirror on the destination), so records keep their partition, headers and timestamp. Mirror mode has requirements that no Kafka Connect key can carry: " +
			"(1) the destination topic must already exist with at least as many partitions as the source (it is never created); " +
			"(2) Conduit's own configuration pipelines.error-recovery.max-same-record-retries must be 1 or more, or the destination refuses to open (KAFKA_MIRROR_RECOVERY_UNBOUNDED); " +
			"(3) the destination topic's retention.ms must exceed the age of the records you copy, its message.timestamp.type must be CreateTime, and the connector must be allowed to describe its configuration, or records are refused (KAFKA_TIMESTAMP_OLDER_THAN_RETENTION, KAFKA_TIMESTAMP_TYPE_LOG_APPEND, KAFKA_TOPIC_CONFIG_UNREADABLE); " +
			"(4) keep the default dead-letter queue (window-size 1, window-nack-threshold 0). " +
			"The destination also does not sync topic configuration, ACLs or consumer offsets, as migrate already reports for MirrorMaker. " +
			mirrorMinConduitSentence(srcVer, dstVer) +
			fmt.Sprintf("Both plugin references are pinned to builtin:kafka@%s: a Conduit whose built-in Kafka connector is any other version refuses the file with a plugin-not-found error, "+
				"because an older connector (v0.14 to v0.18.0) would run mirror mode without the protections. "+
				"To run the file on a newer Conduit, run migrate again with that Conduit, or check that its built-in Kafka connector is %s or newer and change the version after @.",
				srcVer, srcVer),
		Fix: "Create the destination topic, set pipelines.error-recovery.max-same-record-retries (10 is a reasonable start) in Conduit's configuration, and check the destination topic's retention and timestamp type. See docs/operations/kafka-mirror.md in the `conduit-connector-kafka` repository.",
	}}, nil
}

// mirrorMinConduitSentence states the minimum Conduit release for the pinned
// connector versions. When no release bundles them yet it says so instead of
// naming a release it cannot vouch for.
func mirrorMinConduitSentence(srcVer, dstVer string) string {
	if r := mirrorMinConduit(srcVer, dstVer); r != "" {
		return fmt.Sprintf("Minimum Conduit version: %s, the first release whose built-in Kafka connector is %s. ", r, srcVer)
	}
	return fmt.Sprintf("Minimum Conduit version: no published release bundles Kafka connector %s yet; use a Conduit whose built-in Kafka connector is exactly that version. ", srcVer)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9._/:=@+-]+$`)

// shellQuote quotes s for a POSIX shell when it has a character the shell
// would interpret, so a command in the report runs with s as written.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
