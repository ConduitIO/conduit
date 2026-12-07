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

package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	provyaml "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"github.com/matryer/is"
)

// The Debezium Postgres class is written in Debezium-compatible output mode
// (#3682, #3683): debezium.* settings on the source, the debezium.encode
// processor on the Kafka destination, and a coded refusal for every key the
// mode cannot reproduce exactly.

const dbzJSON = "org.apache.kafka.connect.json.JsonConverter"

// dbzBase is the connector of the migration walkthrough: pgoutput, a literal
// table list and JsonConverter with schemas on both sides.
const dbzBase = "name=shop-cdc\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n" +
	"database.hostname=pg.example\ndatabase.port=5432\ndatabase.user=u\ndatabase.password=${env:DB_PASSWORD}\ndatabase.dbname=shop\n" +
	"plugin.name=pgoutput\ntopic.prefix=shop\ntable.include.list=public.customers,public.orders\n" +
	"key.converter=" + dbzJSON + "\nvalue.converter=" + dbzJSON + "\n" +
	"key.converter.schemas.enable=true\nvalue.converter.schemas.enable=true\n"

func dbzRun(t *testing.T, extra string) (Result, kcmigrate.ReportConnector, string) {
	t.Helper()
	res := runRealRaw(t, "dbz.properties", dbzBase+extra, nil, false)
	return res, res.Report.Connectors[0], file(res, "pipelines/shop-cdc.yaml")
}

// dbzKeyRun runs a config with the converter and the table keys replaced by
// extra: the base without its converter lines.
func dbzRunWithout(t *testing.T, drop []string, extra string) (Result, kcmigrate.ReportConnector, string) {
	t.Helper()
	var keep []string
	for _, l := range strings.Split(strings.TrimSuffix(dbzBase, "\n"), "\n") {
		k, _, _ := strings.Cut(l, "=")
		drop := func() bool {
			for _, d := range drop {
				if k == d {
					return true
				}
			}
			return false
		}
		if !drop() {
			keep = append(keep, l)
		}
	}
	res := runRealRaw(t, "dbz.properties", strings.Join(keep, "\n")+"\n"+extra, nil, false)
	return res, res.Report.Connectors[0], file(res, "pipelines/shop-cdc.yaml")
}

// parsePipeline parses the generated file with the engine's own parser and
// returns the settings of a connector and of its first processor.
func parsedSettings(t *testing.T, yaml, connector string) (settings, processor map[string]string, processorPlugin string) {
	t.Helper()
	ps, err := provyaml.NewParser(log.Nop()).Parse(context.Background(), bytes.NewReader([]byte(yaml)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ps[0].Connectors {
		if c.ID != connector {
			continue
		}
		settings = c.Settings
		if len(c.Processors) > 0 {
			return settings, c.Processors[0].Settings, c.Processors[0].Plugin
		}
		return settings, nil, ""
	}
	t.Fatalf("no connector %s in the pipeline", connector)
	return nil, nil, ""
}

// #3683: the pipeline carries the Debezium-mode settings and the encoder.
func TestDebeziumPostgres_WritesDebeziumMode(t *testing.T) {
	is := is.New(t)
	res, rc, yaml := dbzRun(t, "errors.tolerance=none\nproducer.override.acks=all\n")

	src, _, _ := parsedSettings(t, yaml, "source")
	is.Equal(src["debezium.enabled"], "true")
	is.Equal(src["debezium.topic.prefix"], "shop")
	is.Equal(src["snapshotMode"], "never") // the mode has no snapshot (no op r)
	is.Equal(src["cdcMode"], "logrepl")
	is.Equal(src["sdk.schema.extract.key.enabled"], "false")
	is.Equal(src["sdk.schema.extract.payload.enabled"], "false")
	is.Equal(src["debezium.compat"], "${KC_SHOP_CDC_DEBEZIUM_COMPAT}")

	dst, enc, plug := parsedSettings(t, yaml, "destination")
	is.Equal(plug, "debezium.encode")
	is.Equal(dst["acks"], "all")
	is.Equal(enc["key.converter"], "json")
	is.Equal(enc["value.converter"], "json")
	is.Equal(enc["key.json.schemas.enable"], "true")
	is.Equal(enc["value.json.schemas.enable"], "true")
	// The same variable on the source and the encoder: they must agree.
	is.Equal(enc["debezium.compat"], src["debezium.compat"])
	is.Equal(enc["debezium.extended.headers.enabled"], "${KC_SHOP_CDC_DEBEZIUM_EXTENDED_HEADERS}")
	is.True(strings.Contains(yaml, "window-size: 1") && strings.Contains(yaml, "window-nack-threshold: 0"))

	// The entries point at what they became.
	e := entryFor(rc, "topic.prefix")
	is.Equal(e.Status, kcmigrate.StatusTranslated)
	is.True(!e.Blocking)
	is.Equal(e.Target.ConfigPath, "/pipelines/0/connectors/0/settings/debezium.topic.prefix")
	e = entryFor(rc, "key.converter")
	is.Equal(e.Status, kcmigrate.StatusTranslated)
	is.Equal(e.Target.ConfigPath, "/pipelines/0/connectors/1/processors/0/settings/key.converter")

	// #3682: nothing says the mode does not exist, and nothing claims NULLs.
	for _, e := range rc.Entries {
		is.True(e.Code != "kc.target_capability_missing" || !strings.Contains(e.Reason, "not in the released connector"))
	}
	for _, n := range rc.Notes {
		is.True(n.Code != "kc.output_shape_differs")
		is.True(!strings.Contains(n.Reason+n.Fix, "#3032"))
		is.True(!strings.Contains(n.Reason, "Conduit writes NULL"))
	}

	// What stays explicit: where the pipeline starts, and the Debezium version.
	codes := map[string]bool{}
	for _, n := range rc.Notes {
		if n.Blocking {
			codes[n.Code] = true
		}
	}
	is.True(codes["kc.resume_unavailable"])
	is.True(codes["kc.setting_required"])
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.True(strings.Contains(string(secretsTemplate0(res)), "KC_SHOP_CDC_DEBEZIUM_COMPAT="))
	is.True(strings.Contains(string(secretsTemplate0(res)), "KC_SHOP_CDC_DEBEZIUM_EXTENDED_HEADERS="))
}

func secretsTemplate0(res Result) []byte { return []byte(file(res, "secrets.env.template")) }

// A connector that sets extended.headers.enabled needs no variable for it, and
// its converter settings carry through.
func TestDebeziumPostgres_EncoderSettingsFromKeys(t *testing.T) {
	is := is.New(t)
	_, rc, yaml := dbzRunWithout(t, []string{"key.converter.schemas.enable", "value.converter.schemas.enable"},
		"extended.headers.enabled=true\ntombstones.on.delete=false\n"+
			"key.converter.schemas.enable=false\nvalue.converter.schemas.enable=false\n"+
			"key.converter.decimal.format=NUMERIC\nvalue.converter.decimal.format=numeric\n"+
			"money.fraction.digits=4\nunavailable.value.placeholder=__x__\n")
	_, enc, _ := parsedSettings(t, yaml, "destination")
	is.Equal(enc["debezium.extended.headers.enabled"], "true")
	is.Equal(enc["tombstones.on.delete"], "false")
	is.Equal(enc["key.json.schemas.enable"], "false")
	is.Equal(enc["value.json.schemas.enable"], "false")
	is.Equal(enc["json.decimal.format"], "NUMERIC")
	src, _, _ := parsedSettings(t, yaml, "source")
	is.Equal(src["debezium.money.fraction.digits"], "4")
	is.Equal(src["debezium.unavailable.value.placeholder"], "__x__")
	for _, n := range rc.Notes {
		is.True(!strings.HasSuffix(n.Rule, "/debezium.extended.headers.enabled")) // no variable question
	}
}

// Invariant 6: the encoder has one json.decimal.format for the key and the
// value, so converters that disagree (an unset side is BASE64) are refused
// and nothing is written for either.
func TestDebeziumPostgres_DecimalFormatSidesMustAgree(t *testing.T) {
	for name, extra := range map[string]string{
		"only key":   "key.converter.decimal.format=NUMERIC\n",
		"only value": "value.converter.decimal.format=NUMERIC\n",
		"differ":     "key.converter.decimal.format=NUMERIC\nvalue.converter.decimal.format=BASE64\n",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			_, rc, yaml := dbzRun(t, extra)
			_, enc, _ := parsedSettings(t, yaml, "destination")
			_, ok := enc["json.decimal.format"]
			is.True(!ok) // never written from one side
			blocked := 0
			for _, k := range []string{"key.converter.decimal.format", "value.converter.decimal.format"} {
				if e := entryFor(rc, k); e.Blocking {
					blocked++
					is.Equal(e.Status, kcmigrate.StatusUnsupported)
					is.True(strings.Contains(e.Reason, "differ"))
				}
			}
			is.True(blocked >= 1)
		})
	}
	t.Run("agree", func(t *testing.T) {
		is := is.New(t)
		_, rc, yaml := dbzRun(t, "key.converter.decimal.format=NUMERIC\nvalue.converter.decimal.format=NUMERIC\n")
		_, enc, _ := parsedSettings(t, yaml, "destination")
		is.Equal(enc["json.decimal.format"], "NUMERIC")
		is.True(!entryFor(rc, "key.converter.decimal.format").Blocking)
		is.True(!entryFor(rc, "value.converter.decimal.format").Blocking)
	})
}

// Invariant 3: the halting dead-letter queue is written whatever the config
// says, because debezium.encode refuses to start otherwise.
func TestDebeziumPostgres_HaltsOnFirstFailure(t *testing.T) {
	is := is.New(t)
	_, _, yaml := dbzRun(t, "") // no errors.tolerance key
	is.True(strings.Contains(yaml, "dead-letter-queue:"))
	is.True(strings.Contains(yaml, "window-size: 1"))
	is.True(strings.Contains(yaml, "window-nack-threshold: 0"))
}

// Invariant 3: a producer that does not wait for all replicas cannot write a
// message plan, so the migration blocks instead of writing a pipeline the
// Kafka destination refuses at its first record.
func TestDebeziumPostgres_AcksNotAllBlocks(t *testing.T) {
	is := is.New(t)
	_, rc, yaml := dbzRun(t, "producer.override.acks=1\n")
	var found bool
	for _, n := range rc.Notes {
		if n.Code == "kc.delivery_semantics_differ" {
			found = true
			is.True(n.Blocking)
		}
	}
	is.True(found)
	dst, _, _ := parsedSettings(t, yaml, "destination")
	is.Equal(dst["acks"], "one") // the value is not rewritten to hide the difference
}

// The converters and values the mode cannot reproduce are coded refusals, each
// with its own reason, never written as an approximation.
func TestDebeziumPostgres_RefusesWhatItCannotReproduce(t *testing.T) {
	tests := []struct {
		name   string
		drop   []string
		extra  string
		key    string
		code   string
		reason string
	}{
		{"decoderbufs", []string{"plugin.name"}, "plugin.name=decoderbufs\n", "plugin.name", "kc.debezium_mode_refused", "pgoutput"},
		{"avro key", []string{"key.converter"}, "key.converter=io.confluent.connect.avro.AvroConverter\n", "key.converter", "kc.debezium_mode_refused", "Schema Registry"},
		{"string converter", []string{"value.converter"}, "value.converter=org.apache.kafka.connect.storage.StringConverter\n", "value.converter", "kc.debezium_mode_refused", "JsonConverter"},
		{"keep NULL", nil, "value.converter.replace.null.with.default=false\n", "value.converter.replace.null.with.default", "kc.debezium_mode_refused", "writes the default"},
		{"other converter setting", nil, "value.converter.schemas.cache.size=10\n", "value.converter.schemas.cache.size", "kc.debezium_mode_refused", "no counterpart"},
		{"header converter", nil, "header.converter=org.apache.kafka.connect.json.JsonConverter\n", "header.converter", "kc.debezium_mode_refused", "SimpleHeaderConverter"},
		{"decimal mode", nil, "decimal.handling.mode=double\n", "decimal.handling.mode", "kc.debezium_mode_refused", "precise"},
		{"time mode", nil, "time.precision.mode=connect\n", "time.precision.mode", "kc.debezium_mode_refused", "adaptive"},
		{"transaction topic", nil, "provide.transaction.metadata=true\n", "provide.transaction.metadata", "kc.debezium_mode_refused", "transaction topic"},
		{"skipped operations", nil, "skipped.operations=none\n", "skipped.operations", "kc.debezium_mode_refused", "truncate"},
		{"delimiter", nil, "topic.delimiter=_\n", "topic.delimiter", "kc.debezium_mode_refused", "delimiter"},
		{"naming strategy", nil, "topic.naming.strategy=com.example.Naming\n", "topic.naming.strategy", "kc.debezium_mode_refused", "custom topic naming"},
		{"column exclusion", nil, "column.exclude.list=public.orders.ssn\n", "column.exclude.list", "kc.debezium_mode_refused", "does not have"},
		{"snapshot always", nil, "snapshot.mode=always\n", "snapshot.mode", "kc.debezium_mode_refused", "no snapshot"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			_, rc, _ := dbzRunWithout(t, tt.drop, tt.extra)
			e := entryFor(rc, tt.key)
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			is.True(e.Blocking)
			is.Equal(e.Code, tt.code)
			is.True(strings.Contains(e.Reason, tt.reason)) // the reason says why
			is.True(e.Fix != "")
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
		})
	}
}

// A missing plugin.name is decoderbufs, which the mode is not verified against.
func TestDebeziumPostgres_AbsentPluginNameBlocks(t *testing.T) {
	is := is.New(t)
	_, rc, _ := dbzRunWithout(t, []string{"plugin.name"}, "")
	n, ok := noteWith(rc, "debezium-postgres/defaults/plugin.name")
	is.True(ok)
	is.True(n.Blocking)
	is.True(strings.Contains(n.Reason, "pgoutput"))
}

// The default header converter note ("Conduit carries headers as strings") is
// not true of debezium.encode, which writes typed headers; it stays for the
// OpenCDC pipeline of a connector with transforms.
func TestDebeziumPostgres_HeaderConverterDefaultNote(t *testing.T) {
	is := is.New(t)
	_, rc, _ := dbzRun(t, "")
	for _, n := range rc.Notes {
		is.True(!strings.Contains(n.Reason, "carries headers as metadata strings"))
	}
	_, rc, _ = dbzRun(t, "transforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n")
	var seen bool
	for _, n := range rc.Notes {
		seen = seen || strings.Contains(n.Reason, "carries headers as metadata strings")
	}
	is.True(seen)
}

// A connector with transforms keeps the OpenCDC pipeline: the translated
// transforms run on OpenCDC records, which the encoder cannot read, so no
// Debezium-mode setting is written and the blocking note says why (#3682:
// the mode exists, it does not combine with transforms).
func TestDebeziumPostgres_TransformsKeepTheOpenCDCPipeline(t *testing.T) {
	is := is.New(t)
	_, rc, yaml := dbzRun(t, "transforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n")
	is.True(!strings.Contains(yaml, "debezium.enabled"))
	is.True(!strings.Contains(yaml, "debezium.encode"))
	n, ok := noteWith(rc, "debezium-postgres/notes/kc.output_shape_differs")
	is.True(ok)
	is.True(n.Blocking)
	is.True(strings.Contains(n.Reason, "single message transforms"))
	is.True(!strings.Contains(n.Reason+n.Fix, "#3032"))
	is.True(!strings.Contains(n.Reason, "not available"))
	e := entryFor(rc, "topic.prefix")
	is.Equal(e.Code, "kc.target_capability_missing")
	is.True(e.Blocking)
	is.True(strings.Contains(e.Reason, "single message transforms"))
	is.True(!strings.Contains(e.Reason+e.Fix, "#3032"))
	// The unchanged OpenCDC behavior of the converter defaults.
	var nullNote bool
	for _, n := range rc.Notes {
		nullNote = nullNote || strings.HasSuffix(n.Rule, "/notes/replace-null-with-default")
	}
	is.True(nullNote)
}

// A blank transforms key is no transforms.
func TestDebeziumPostgres_BlankTransformsIsDebeziumMode(t *testing.T) {
	is := is.New(t)
	_, _, yaml := dbzRun(t, "transforms=\n")
	src, _, _ := parsedSettings(t, yaml, "source")
	is.Equal(src["debezium.enabled"], "true")
}

// The variable answers the question the config cannot: --accept-gaps cannot
// answer it, and the pipeline is written stopped with it unfilled.
func TestDebeziumPostgres_VersionVariablesAreBlocking(t *testing.T) {
	is := is.New(t)
	_, rc, _ := dbzRun(t, "")
	var compat, ext bool
	for _, n := range rc.Notes {
		if n.Code != "kc.setting_required" {
			continue
		}
		compat = compat || (strings.HasSuffix(n.Rule, "/debezium.compat") && n.Blocking)
		ext = ext || (strings.HasSuffix(n.Rule, "/debezium.extended.headers.enabled") && n.Blocking)
	}
	is.True(compat && ext)
}

// A converter the connector does not set (the worker's, or Kafka Connect's
// default) is a variable on the encoder, never the encoder's Avro default: with
// a Confluent registry configured, that default would write another wire
// format without a word.
func TestDebeziumPostgres_UnsetConverterIsAVariable(t *testing.T) {
	is := is.New(t)
	_, rc, yaml := dbzRunWithout(t, []string{"key.converter", "value.converter", "key.converter.schemas.enable", "value.converter.schemas.enable"}, "")
	_, enc, _ := parsedSettings(t, yaml, "destination")
	is.Equal(enc["key.converter"], "${KC_SHOP_CDC_KEY_CONVERTER}")
	is.Equal(enc["value.converter"], "${KC_SHOP_CDC_VALUE_CONVERTER}")
	var asked int
	for _, n := range rc.Notes {
		if n.Code == "kc.setting_required" && strings.HasSuffix(n.Rule, ".converter") {
			asked++
			is.True(n.Blocking)
		}
	}
	is.Equal(asked, 2)
}

// The pipeline that starts at its own slot is not run by --accept-gaps alone: it
// takes the named code, as the offset import's note does.
func TestDebeziumPostgres_ResumeNeedsNamedAcceptance(t *testing.T) {
	is := is.New(t)
	res := runRealRaw(t, "dbz.properties", dbzBase, nil, true)
	is.True(!res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)
	res = runRealRaw(t, "dbz.properties", dbzBase, nil, true, "kc.resume_unavailable")
	is.True(!res.OK) // the publication note needs its own name
	res = runRealRaw(t, "dbz.properties", dbzBase, nil, true, "kc.resume_unavailable", "kc.publication_unverified")
	is.True(res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
	is.True(slices.Contains(gapCodes(res, ""), "kc.resume_unavailable")) // the report says what was accepted
}

// The legacy name of topic.prefix is handled as topic.prefix in either mode: in
// Debezium mode it writes debezium.topic.prefix, and with transforms it is the
// refusal of the OpenCDC pipeline, not a setting that pipeline does not have.
func TestDebeziumPostgres_ServerNameAlias(t *testing.T) {
	is := is.New(t)
	_, rc, yaml := dbzRunWithout(t, []string{"topic.prefix"}, "database.server.name=legacy\n")
	src, _, _ := parsedSettings(t, yaml, "source")
	is.Equal(src["debezium.topic.prefix"], "legacy")
	e := entryFor(rc, "database.server.name")
	is.Equal(e.Code, "kc.key_deprecated")
	is.True(!e.Blocking)

	_, rc, yaml = dbzRunWithout(t, []string{"topic.prefix"}, "database.server.name=legacy\ntransforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n")
	is.True(!strings.Contains(yaml, "debezium.topic.prefix"))
	e = entryFor(rc, "database.server.name")
	is.True(e.Blocking)
	is.Equal(e.Status, kcmigrate.StatusUnsupported)
}

// Invariant 3: two migrated connectors on one database never share a
// replication slot or a publication. Each pipeline gets names from its
// connector name (never Debezium's), deterministic, valid Postgres identifiers
// within the 63-byte limit, and distinct even when the names sanitize alike.
func TestDebeziumPostgres_SlotAndPublicationAreUniquePerConnector(t *testing.T) {
	is := is.New(t)
	long := strings.Repeat("Orders-CDC.", 5) + "ab" // 57 bytes
	names := []string{"cdc-a", "cdc-b", "a-b", "a_b", "A.B", long, long + "x", "!!!", strings.Repeat("z", 64)}
	seen := map[string]string{}
	ident := regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	for _, name := range names {
		cfg := strings.Replace(dbzBase, "name=shop-cdc", "name="+name, 1) + "slot.name=debezium\npublication.name=dbz\n"
		res := runRealRaw(t, "dbz.properties", cfg, nil, false)
		var yaml string
		for _, f := range res.Files {
			if strings.HasPrefix(f.Path, "pipelines/") {
				yaml = string(f.Content)
			}
		}
		src, _, _ := parsedSettings(t, yaml, "source")
		slot, pub := src["logrepl.slotName"], src["logrepl.publicationName"]
		is.True(ident.MatchString(slot)) // name
		is.Equal(pub, slot)
		is.True(slot != "debezium" && slot != "dbz") // never Debezium's own
		if other, dup := seen[slot]; dup {
			t.Fatalf("%q and %q share the slot %q", name, other, slot)
		}
		seen[slot] = name
		// Deterministic: the same name, the same slot.
		is.Equal(replicationNameForTest(name), slot)
	}
}

// Both pipelines of one run, on one database, carry different names.
func TestDebeziumPostgres_TwoConnectorsOnOneDatabase(t *testing.T) {
	is := is.New(t)
	mk := func(name, prefix, table string) kcmigrate.Input {
		c := strings.NewReplacer("name=shop-cdc", "name="+name, "topic.prefix=shop", "topic.prefix="+prefix,
			"table.include.list=public.customers,public.orders", "table.include.list=public."+table).Replace(dbzBase)
		return in(name+".properties", c)
	}
	e, err := rules.Builtin()
	is.NoErr(err)
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{mk("cdc-a", "a", "customers"), mk("cdc-b", "b", "numkey")},
	}))
	is.NoErr(err)
	a, _, _ := parsedSettings(t, file(res, "pipelines/cdc-a.yaml"), "source")
	b, _, _ := parsedSettings(t, file(res, "pipelines/cdc-b.yaml"), "source")
	is.True(a["logrepl.slotName"] != b["logrepl.slotName"])
	is.True(a["logrepl.publicationName"] != b["logrepl.publicationName"])
	is.True(a["logrepl.slotName"] != "" && b["logrepl.publicationName"] != "")
}

// A connector with transforms (the OpenCDC pipeline) gets its own names too.
func TestDebeziumPostgres_TransformsPipelineHasItsOwnSlot(t *testing.T) {
	is := is.New(t)
	_, _, yaml := dbzRun(t, "transforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n")
	src, _, _ := parsedSettings(t, yaml, "source")
	is.Equal(src["logrepl.slotName"], replicationNameForTest("shop-cdc"))
}

func replicationNameForTest(id string) string {
	sum := sha256.Sum256([]byte(id))
	slug := regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(id), "_")
	slug = strings.Trim(slug, "_")
	if len(slug) > 46 {
		slug = strings.TrimRight(slug[:46], "_")
	}
	if slug == "" {
		return "conduit_" + hex.EncodeToString(sum[:4])
	}
	return "conduit_" + slug + "_" + hex.EncodeToString(sum[:4])
}

// The refusals that drop a data-protection or semantics setting are not
// accepted by --accept-gaps, not even together with the resume code: the
// pipeline would publish a column the connector excluded or masked, or write
// other bytes, operations or topics. Each needs kc.debezium_mode_refused by
// name, and then the report lists it.
func TestDebeziumPostgres_RefusalsNeedNamedAcceptance(t *testing.T) {
	const refused = "kc.debezium_mode_refused"
	tests := map[string]struct {
		drop  []string
		extra string
	}{
		"column exclusion":       {nil, "column.exclude.list=public.orders.ssn\n"},
		"column inclusion":       {nil, "column.include.list=public.orders.id\n"},
		"message key columns":    {nil, "message.key.columns=public.orders:id\n"},
		"column masking":         {nil, "column.mask.with.8.chars=public.orders.ssn\n"},
		"column hashing":         {nil, "column.mask.hash.SHA-256.with.salt.s=public.orders.ssn\n"},
		"column truncation":      {nil, "column.truncate.to.4.chars=public.orders.note\n"},
		"time precision":         {nil, "time.precision.mode=connect\n"},
		"decimal handling":       {nil, "decimal.handling.mode=string\n"},
		"binary handling":        {nil, "binary.handling.mode=hex\n"},
		"keep NULL":              {nil, "value.converter.replace.null.with.default=false\n"},
		"decimal format differs": {nil, "key.converter.decimal.format=NUMERIC\n"},
		"skipped operations":     {nil, "skipped.operations=u,t\n"},
		"topic delimiter":        {nil, "topic.delimiter=_\n"},
		"avro key":               {[]string{"key.converter"}, "key.converter=io.confluent.connect.avro.AvroConverter\n"},
		"decoderbufs":            {[]string{"plugin.name"}, "plugin.name=decoderbufs\n"},
		"absent plugin.name":     {[]string{"plugin.name"}, ""},
		"transaction topic":      {nil, "provide.transaction.metadata=true\n"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			var keep []string
			for _, l := range strings.Split(strings.TrimSuffix(dbzBase, "\n"), "\n") {
				k, _, _ := strings.Cut(l, "=")
				if !slices.Contains(tt.drop, k) {
					keep = append(keep, l)
				}
			}
			cfg := strings.Join(keep, "\n") + "\n" + tt.extra
			// Everything else accepted by name or plainly.
			res := runRealRaw(t, "dbz.properties", cfg, nil, true, "kc.resume_unavailable", "kc.publication_unverified")
			is.True(!res.OK)
			is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)
			codes := []string{"kc.resume_unavailable", "kc.publication_unverified", refused}
			if name == "absent plugin.name" || name == "no table list" {
				codes = append(codes, "kc.default_differs") // a default note is named by its own code
			}
			res = runRealRaw(t, "dbz.properties", cfg, nil, true, codes...)
			is.True(res.OK)
			is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
		})
	}
}

// A refused converter, accepted by name, still does not leave the encoder on
// its Avro default: it is a variable that fails the start until it is filled.
func TestDebeziumPostgres_RefusedConverterIsNeverTheAvroDefault(t *testing.T) {
	is := is.New(t)
	var keep []string
	for _, l := range strings.Split(strings.TrimSuffix(dbzBase, "\n"), "\n") {
		if !strings.HasPrefix(l, "key.converter") {
			keep = append(keep, l)
		}
	}
	cfg := strings.Join(keep, "\n") + "\nkey.converter=io.confluent.connect.avro.AvroConverter\n"
	res := runRealRaw(t, "dbz.properties", cfg, nil, true, "kc.resume_unavailable", "kc.publication_unverified", "kc.debezium_mode_refused")
	_, enc, _ := parsedSettings(t, file(res, "pipelines/shop-cdc.yaml"), "destination")
	is.Equal(enc["key.converter"], "${KC_SHOP_CDC_KEY_CONVERTER}")
}

// A pipeline names its variables, and Conduit expands only the ones on its
// allow list, so the template says to list them.
func TestDebeziumPostgres_TemplateNamesTheAllowList(t *testing.T) {
	is := is.New(t)
	res, _, _ := dbzRun(t, "")
	tpl := file(res, "secrets.env.template")
	is.True(strings.Contains(tpl, "# --env.allow KC_SHOP_CDC_SOURCE_URL,KC_SHOP_CDC_DEBEZIUM_COMPAT,KC_SHOP_CDC_DEBEZIUM_EXTENDED_HEADERS,KC_SHOP_CDC_DESTINATION_SERVERS"))
}

// The publication Debezium streams may restrict columns or rows (Postgres 15
// and later), which migrate cannot read and the pipeline's own publication
// would not reproduce: a blocking note that plain --accept-gaps does not
// accept, in both pipeline shapes, and that the cutover preflight clears once
// it has read the server (Request.VerifiedPublications).
func TestDebeziumPostgres_PublicationUnverified(t *testing.T) {
	const code = "kc.publication_unverified"
	for name, extra := range map[string]string{
		"debezium mode":     "",
		"with transforms":   "transforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n",
		"named publication": "publication.name=shop_pub\n",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			_, rc, _ := dbzRun(t, extra)
			n, ok := noteWith(rc, "debezium-postgres/notes/"+code)
			is.True(ok)
			is.True(n.Blocking)
			is.True(strings.Contains(n.Reason, "column list") && strings.Contains(n.Reason, "row filter"))
			is.True(NeedsNamedAcceptance(n))
			if extra == "publication.name=shop_pub\n" {
				is.True(strings.Contains(n.Reason, "shop_pub"))
			} else {
				is.True(strings.Contains(n.Reason, "dbz_publication"))
			}
		})
	}
	// Plain --accept-gaps, with every other code named, leaves it blocking.
	is := is.New(t)
	res := runRealRaw(t, "dbz.properties", dbzBase, nil, true, "kc.resume_unavailable")
	is.True(!res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)

	// The cutover preflight verified the server: the note is gone.
	e, err := rules.Builtin()
	is.NoErr(err)
	res, err = Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: true, AcceptCodes: []string{"kc.resume_unavailable"},
		Inputs:               []kcmigrate.Input{in("dbz.properties", dbzBase)},
		VerifiedPublications: map[string]bool{"shop-cdc": true},
	}))
	is.NoErr(err)
	_, still := noteWith(res.Report.Connectors[0], "debezium-postgres/notes/"+code)
	is.True(!still)
	is.True(res.OK)
}

// Debezium mode fails closed on a key no rule classifies: plain --accept-gaps
// would drop it, and it may change the bytes (post.processors=reselector
// replaces unchanged-TOAST placeholders with the real value) or the topics. It
// is kc.key_unknown to the engine and kc.debezium_mode_refused to the
// acceptance, in either pipeline shape.
func TestDebeziumPostgres_UnknownKeysNeedNamedAcceptance(t *testing.T) {
	for name, extra := range map[string]string{
		"made-up key":                 "some.future.debezium.setting=true\n",
		"post processors":             "post.processors=reselector\n",
		"made-up key with transforms": "some.future.debezium.setting=true\ntransforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res, rc, _ := dbzRun(t, extra)
			key := strings.SplitN(extra, "=", 2)[0]
			e := entryFor(rc, key)
			is.True(e.Blocking)
			is.Equal(e.Code, "kc.debezium_mode_refused")
			is.True(!res.OK)
			codes := []string{"kc.resume_unavailable", "kc.publication_unverified"}
			if strings.Contains(extra, "transforms") {
				codes = append(codes, "kc.output_shape_differs", "kc.smt_unsupported", "kc.smt_class_unverified")
			}
			res = runRealRaw(t, "dbz.properties", dbzBase+extra, nil, true, codes...)
			is.True(!res.OK)
			is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)
			if !strings.Contains(extra, "transforms") { // the chain has refusals of its own
				res = runRealRaw(t, "dbz.properties", dbzBase+extra, nil, true, append(codes, "kc.debezium_mode_refused")...)
				is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
			}
		})
	}
}

// #3730: from builtin:postgres v0.25.2 the source stops at a TRUNCATE with
// postgres.source.truncate_refused, where Debezium skips it by default. The
// report says so for skipped.operations=t and for the absent key, on both the
// Debezium-mode and the OpenCDC pipeline, and names the opt-in. It does not
// block (the source fails closed, so no record is lost or changed) and migrate
// never writes the opt-in itself: setting it would turn a stop into silent
// destination drift.
func TestDebeziumPostgres_ReportsTruncateStop(t *testing.T) {
	const transforms = "transforms=t\ntransforms.t.type=org.apache.kafka.connect.transforms.Filter\n"
	for name, tc := range map[string]struct {
		extra  string
		viaKey bool
	}{
		"absent":                 {"", false},
		"absent with transforms": {transforms, false},
		"explicit t":             {"skipped.operations=t\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res, rc, _ := dbzRun(t, tc.extra)
			var text, code string
			var blocking bool
			if tc.viaKey {
				e := entryFor(rc, "skipped.operations")
				text, code, blocking = e.Reason+" "+e.Fix, e.Code, e.Blocking
				is.Equal(string(e.Status), "approximated")
			} else {
				n, ok := noteWith(rc, "debezium-postgres/defaults/skipped.operations")
				is.True(ok)
				text, code, blocking = n.Reason+" "+n.Fix, n.Code, n.Blocking
			}
			is.True(!blocking)
			is.True(code == "kc.key_approximated" || code == "kc.default_differs")
			is.True(strings.Contains(text, "postgres.source.truncate_refused"))
			is.True(strings.Contains(text, "logrepl.allowTruncateSkip"))
			is.True(!strings.Contains(text, "Truncates are skipped"))
			// Never written by migrate, in any generated pipeline.
			for _, f := range res.Files {
				if strings.HasPrefix(f.Path, "pipelines/") {
					is.True(!strings.Contains(string(f.Content), "allowTruncateSkip"))
				}
			}
		})
	}
}
