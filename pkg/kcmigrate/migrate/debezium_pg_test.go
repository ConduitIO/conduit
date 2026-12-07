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
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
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
	res := runReal(t, "dbz.properties", dbzBase+extra, nil, false)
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
	res := runReal(t, "dbz.properties", strings.Join(keep, "\n")+"\n"+extra, nil, false)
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
		{"decoderbufs", []string{"plugin.name"}, "plugin.name=decoderbufs\n", "plugin.name", "kc.key_unsupported", "pgoutput"},
		{"avro key", []string{"key.converter"}, "key.converter=io.confluent.connect.avro.AvroConverter\n", "key.converter", "kc.key_unsupported", "Schema Registry"},
		{"string converter", []string{"value.converter"}, "value.converter=org.apache.kafka.connect.storage.StringConverter\n", "value.converter", "kc.key_unsupported", "JsonConverter"},
		{"keep NULL", nil, "value.converter.replace.null.with.default=false\n", "value.converter.replace.null.with.default", "kc.key_unsupported", "writes the default"},
		{"other converter setting", nil, "value.converter.schemas.cache.size=10\n", "value.converter.schemas.cache.size", "kc.key_unsupported", "no counterpart"},
		{"header converter", nil, "header.converter=org.apache.kafka.connect.json.JsonConverter\n", "header.converter", "kc.key_unsupported", "SimpleHeaderConverter"},
		{"decimal mode", nil, "decimal.handling.mode=double\n", "decimal.handling.mode", "kc.key_unsupported", "precise"},
		{"time mode", nil, "time.precision.mode=connect\n", "time.precision.mode", "kc.key_unsupported", "adaptive"},
		{"transaction topic", nil, "provide.transaction.metadata=true\n", "provide.transaction.metadata", "kc.output_shape_differs", "transaction topic"},
		{"skipped operations", nil, "skipped.operations=none\n", "skipped.operations", "kc.key_unsupported", "truncate"},
		{"delimiter", nil, "topic.delimiter=_\n", "topic.delimiter", "kc.key_unsupported", "delimiter"},
		{"naming strategy", nil, "topic.naming.strategy=com.example.Naming\n", "topic.naming.strategy", "kc.key_unsupported", "custom topic naming"},
		{"column exclusion", nil, "column.exclude.list=public.orders.ssn\n", "column.exclude.list", "kc.target_capability_missing", "does not have"},
		{"snapshot always", nil, "snapshot.mode=always\n", "snapshot.mode", "kc.key_unsupported", "no snapshot"},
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
	res := runReal(t, "dbz.properties", dbzBase, nil, true)
	is.True(!res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)
	res = runReal(t, "dbz.properties", dbzBase, nil, true, "kc.resume_unavailable")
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
