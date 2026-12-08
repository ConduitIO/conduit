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
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt/smttest"
	"github.com/matryer/is"
)

// namedEntry is a blocking entry with a code NamedAcceptanceCodes lists.
func namedEntry() kcmigrate.Entry {
	return kcmigrate.Entry{
		Key: "transforms", Status: kcmigrate.StatusUnsupported, Blocking: true,
		Code: kcmigrate.CodeSMTUnsupported.Reason(), Reason: "r", Fix: "f",
		Origin: kcmigrate.Origin{File: "c.properties", Line: 3},
	}
}

// TestNamedAcceptance_CoversEntries: a blocking entry whose code is named is
// not accepted by plain AcceptGaps in any of the three places that decide
// (acceptedGaps, verdict, pipelineStatus), and is accepted, listed with its
// code, once AcceptCodes names it. An entry with another code stays under
// plain AcceptGaps, and a name without AcceptGaps accepts nothing.
func TestNamedAcceptance_CoversEntries(t *testing.T) {
	other := kcmigrate.Entry{
		Key: "x", Status: kcmigrate.StatusUnsupported, Blocking: true,
		Code: kcmigrate.CodeKeyConflict.Reason(), Reason: "r", Fix: "f",
	}
	connector := func(entries ...kcmigrate.Entry) *kcmigrate.Report {
		rep := kcmigrate.NewReport("v")
		rep.Connectors = []kcmigrate.ReportConnector{{
			Name: "c", Pipeline: "c.yaml", Entries: entries,
		}}
		rep.Summarize()
		return rep
	}
	code := kcmigrate.CodeSMTUnsupported.Reason()
	codes := func(gaps []kcmigrate.AcceptedGap) []string {
		var out []string
		for _, g := range gaps {
			out = append(out, g.Code)
		}
		return out
	}

	tests := []struct {
		name       string
		entries    []kcmigrate.Entry
		req        Request
		wantOK     bool
		wantStatus kcmigrate.PipelineStatus
		wantGaps   []string
	}{
		{
			name:    "plain accept-gaps leaves a named entry blocking",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "an unrelated code does not accept it",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true, AcceptCodes: []string{"kc.key_conflict"}},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "naming the code accepts it and lists it with its code",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true, AcceptCodes: []string{code}},
			wantOK: true, wantStatus: kcmigrate.PipelineRunning, wantGaps: []string{code},
		},
		{
			name:    "a name without accept-gaps accepts nothing",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptCodes: []string{code}},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "a plain blocking entry stays under accept-gaps alone",
			entries: []kcmigrate.Entry{other}, req: Request{AcceptGaps: true},
			wantOK: true, wantStatus: kcmigrate.PipelineRunning, wantGaps: []string{"kc.key_conflict"},
		},
		{
			name:    "a named entry beside a plain one blocks, and only the plain one is listed",
			entries: []kcmigrate.Entry{other, namedEntry()}, req: Request{AcceptGaps: true},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: []string{"kc.key_conflict"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rep := connector(tt.entries...)
			if tt.req.AcceptGaps { // Run lists accepted gaps only under --accept-gaps
				is.Equal(codes(acceptedGaps(rep, tt.req)), tt.wantGaps)
			}
			is.Equal(verdict(rep, tt.req), tt.wantOK)
			is.Equal(pipelineStatus(rep.Connectors[0], "", tt.req, false), tt.wantStatus)
		})
	}

	// The note side keeps working through the same code list.
	n := kcmigrate.Note{Code: code, Blocking: true, Rule: "any"}
	is := is.New(t)
	is.True(NeedsNamedAcceptance(n))
	is.True(!NeedsNamedAcceptance(kcmigrate.Note{Code: code, Blocking: false}))
	is.True(NeedsNamedAcceptance(kcmigrate.Note{Rule: NamedAcceptanceRules[0], Blocking: true}))
}

// TestNamedAcceptance_EverySMTRefusalCodeIsListed: every code the smt package
// can write on an entry is in NamedAcceptanceCodes, so a code added there
// cannot ship accepted by plain --accept-gaps, except the two that only
// appear in a chain whose transforms entry already carries a listed code.
// TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking proves the claim for
// kc.target_capability_missing with a real class; kc.key_unknown makes its
// translator refuse the chain, which writes the transforms entry.
func TestNamedAcceptance_EverySMTRefusalCodeIsListed(t *testing.T) {
	is := is.New(t)
	accompanied := map[string]bool{
		kcmigrate.CodeKeyUnknown.Reason():              true,
		kcmigrate.CodeTargetCapabilityMissing.Reason(): true,
	}
	for _, code := range smt.RefusalCodes() {
		if accompanied[code] {
			is.True(!slices.Contains(NamedAcceptanceCodes, code)) // it would change every other key that uses it
			continue
		}
		is.True(slices.Contains(NamedAcceptanceCodes, code)) // a refusal code that plain --accept-gaps accepts
	}
	for _, code := range NamedAcceptanceCodes {
		if code == kcmigrate.CodeDebeziumModeRefused.Reason() || code == kcmigrate.CodePublicationUnverified.Reason() {
			continue // the Debezium Postgres rules write it, not the smt package
		}
		is.True(slices.Contains(smt.RefusalCodes(), code)) // a named code the smt package never writes
	}
}

// pgChain is a Debezium Postgres connector with the transforms in chain; its
// own findings (topic.prefix needs the Debezium output mode) are plain
// blocking entries, which --accept-gaps alone accepts.
func pgChain(chain string) string {
	return "name=orders-cdc\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n" +
		"database.hostname=pg.example\ndatabase.port=5432\ndatabase.user=u\ndatabase.password=${env:DB_PASSWORD}\ndatabase.dbname=orders\n" +
		"topic.prefix=shop\ntable.include.list=public.orders\n" +
		"key.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n" +
		"value.converter.schemas.enable=false\nkey.converter.schemas.enable=false\n" + chain
}

func runPG(t *testing.T, config string, accept bool, codes ...string) Result {
	t.Helper()
	return runReal(t, "pg.properties", config, nil, accept, codes...)
}

// runReal runs config through the production rules, with translators (nil for
// the shipped, empty registry).
// runReal is runRealRaw that, under --accept-gaps, also names
// kc.publication_unverified: these tests are about the transform chain, and the
// Debezium Postgres class carries that note whatever the chain says.
func runReal(t *testing.T, name, config string, translators *smt.Registry, accept bool, codes ...string) Result {
	t.Helper()
	if accept {
		codes = append(slices.Clone(codes), "kc.publication_unverified")
	}
	return runRealRaw(t, name, config, translators, accept, codes...)
}

// runRealRaw runs migrate with the production rules and exactly the codes it is given.
func runRealRaw(t *testing.T, name, config string, translators *smt.Registry, accept bool, codes ...string) Result {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
		Inputs: []kcmigrate.Input{in(name, config)}, Translators: translators,
	}))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking: a ReplaceField exclude
// is a column Kafka Connect removed. --accept-gaps alone would run the
// pipeline without it and deliver the column, so the run fails, the pipeline
// is written stopped (never running), and the report lists no accepted gap
// for the chain. Naming kc.smt_unsupported accepts the chain, and the report
// says so with the code. A part of a chain that carries only
// kc.target_capability_missing (PartitionRouting) is refused the same way.
func TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking(t *testing.T) {
	const code = "kc.smt_unsupported"
	chains := map[string]string{
		"ReplaceField exclude": "transforms=drop\ntransforms.drop.type=org.apache.kafka.connect.transforms.ReplaceField$Value\ntransforms.drop.exclude=ssn\n",
		"ReplaceField include after a valid unwrap": "transforms=u,inc\ntransforms.u.type=io.debezium.transforms.ExtractNewRecordState\ntransforms.u.replace.null.with.default=false\n" +
			"transforms.inc.type=org.apache.kafka.connect.transforms.ReplaceField$Value\ntransforms.inc.include=id\ntransforms.inc.replace.null.with.default=false\n",
		"PartitionRouting only": "transforms=route\ntransforms.route.type=io.debezium.transforms.partitions.PartitionRouting\n" +
			"transforms.route.partition.payload.fields=change.customer_id\ntransforms.route.partition.topic.num=6\n",
	}
	for name, chain := range chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			cfg := pgChain(chain)

			res := runPG(t, cfg, true) // plain --accept-gaps
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "status: stopped"))
			is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "status: running"))
			for _, g := range res.Report.AcceptedGaps {
				is.True(g.Code != code) // nothing of the chain is listed as accepted
			}
			is.True(entryFor(rc, "transforms").Blocking)

			res = runPG(t, cfg, false, code) // a name alone accepts nothing
			is.True(!res.OK)

			res = runPG(t, cfg, true, code)
			is.True(res.OK)
			is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
			var listed []string
			for _, g := range res.Report.AcceptedGaps {
				if g.Key == "transforms" {
					listed = append(listed, g.Code)
				}
			}
			is.Equal(listed, []string{code}) // the chain is listed with its code
			is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "processors:"))
		})
	}
}

const (
	filterClass    = "org.apache.kafka.connect.transforms.Filter"
	tombstoneClass = "org.apache.kafka.connect.transforms.predicates.RecordIsTombstone"
	shapeCode      = "kc.output_shape_differs"
)

// realFilter registers the fixture Drop translator for the real Filter class
// and Always for RecordIsTombstone, so a test runs real class names through
// a class migrate handles. The registry does not mark any class Supported:
// the production default deny stays on.
func realFilter() *smt.Registry {
	return smttest.Aliased(map[string]string{filterClass: smttest.Drop}, map[string]string{tombstoneClass: smttest.Always})
}

const tombstoneFilter = "transforms=f\ntransforms.f.type=" + filterClass + "\ntransforms.f.predicate=tomb\n" +
	"predicates=tomb\npredicates.tomb.type=" + tombstoneClass + "\n"

func gapCodes(res Result, key string) []string {
	var out []string
	for _, g := range res.Report.AcceptedGaps {
		if g.Key == key {
			out = append(out, g.Code)
		}
	}
	return out
}

// TestSMT_MySQLChain_NeedsNamedAcceptance: Filter and RecordIsTombstone do
// not reshape anything, and a translator for them is registered, yet on
// Debezium MySQL (no verified reference behaviour: its tombstone behaviour is
// UNVERIFIED and it writes zero values for NULL) the chain is refused with
// kc.smt_class_unverified, and --accept-gaps alone does not accept it. The
// MySQL output-shape note is named in every run, so the chain is the only
// thing left to accept. The same chain on the Postgres source translates.
func TestSMT_MySQLChain_NeedsNamedAcceptance(t *testing.T) {
	const code = "kc.smt_class_unverified"
	is := is.New(t)
	cfg := mysqlBase + "database.include.list=shop\ndatabase.ssl.mode=disabled\ntable.include.list=shop.orders\n" + tombstoneFilter

	res := runReal(t, "my.properties", cfg, realFilter(), true, shapeCode)
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.Equal(entryFor(rc, "transforms").Code, code)        // the chain-level entry carries the one code to name
	is.Equal(entryFor(rc, "transforms.f.type").Code, code) // the Filter is refused though a translator exists
	is.Equal(entryFor(rc, "predicates.tomb.type").Code, code)
	is.True(len(gapCodes(res, "transforms")) == 0)
	is.True(!strings.Contains(file(res, "pipelines/my.yaml"), "plugin: filter"))

	res = runReal(t, "my.properties", cfg, realFilter(), false, shapeCode, code) // names alone accept nothing
	is.True(!res.OK)

	res = runReal(t, "my.properties", cfg, realFilter(), true, shapeCode, code)
	is.True(res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
	is.Equal(gapCodes(res, "transforms"), []string{code})
	is.True(!strings.Contains(file(res, "pipelines/my.yaml"), "processors:")) // runs without the chain

	// Control: the Postgres source is verified, so the same chain translates.
	res = runReal(t, "pg.properties", pgChain(keepNull+tombstoneFilter), realFilter(), false)
	rc = res.Report.Connectors[0]
	is.Equal(entryFor(rc, "transforms.f.type").Status, kcmigrate.StatusTranslated)
	is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "plugin: filter"))
}

// keepNull makes both JsonConverters keep NULL, so the converter default is
// not what a test is about.
const keepNull = "key.converter.replace.null.with.default=false\nvalue.converter.replace.null.with.default=false\n"

// TestSMT_ConverterDefault_NeedsNamedAcceptance: a Debezium Postgres chain
// that translates still hands the consumer a column default where Kafka
// Connect's JsonConverter (default replace.null.with.default=true) wrote one
// and Conduit writes NULL. The chain is emitted, but the run is blocking
// under kc.smt_converter_default and --accept-gaps alone does not accept it.
// Naming it accepts the difference and lists it. With both converters keeping
// NULL (or writing no schema) nothing blocks; a connector with no chain keeps
// the non-blocking note.
func TestSMT_ConverterDefault_NeedsNamedAcceptance(t *testing.T) {
	const code = "kc.smt_converter_default"
	is := is.New(t)
	cfg := pgChain(tombstoneFilter) // JsonConverter at its default
	// topic.prefix (needs the Debezium output mode) is the connector's own
	// plain blocking finding; --accept-gaps alone accepts it.

	res := runReal(t, "pg.properties", cfg, realFilter(), true)
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	e := entryFor(rc, "transforms")
	is.Equal(e.Code, code)
	is.True(e.Blocking)
	is.True(e.Target != nil)                                                            // the chain is emitted
	is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "plugin: filter")) // and written, stopped
	is.Equal(entryFor(rc, "transforms.f.type").Status, kcmigrate.StatusTranslated)
	is.Equal(len(gapCodes(res, "transforms")), 0)
	is.True(strings.Contains(e.Fix, "replace.null.with.default=false"))

	res = runReal(t, "pg.properties", cfg, realFilter(), false, code) // a name alone accepts nothing
	is.True(!res.OK)

	res = runReal(t, "pg.properties", cfg, realFilter(), true, code)
	is.True(res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
	is.Equal(gapCodes(res, "transforms"), []string{code}) // the report says what was accepted
	is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "plugin: filter"))

	// Converters that keep NULL: no converter-default entry.
	res = runReal(t, "pg.properties", pgChain(keepNull+tombstoneFilter), realFilter(), true)
	is.True(res.OK)
	is.Equal(entryFor(res.Report.Connectors[0], "transforms").Status, kcmigrate.StatusTranslated)

	// One side left on is enough to block.
	oneSide := "key.converter.replace.null.with.default=false\n"
	res = runReal(t, "pg.properties", pgChain(oneSide+tombstoneFilter), realFilter(), true)
	is.True(!res.OK)
	is.Equal(entryFor(res.Report.Connectors[0], "transforms").Code, code)

	// A converter this version does not model is not known to keep NULL.
	unknown := strings.NewReplacer(
		"key.converter=org.apache.kafka.connect.json.JsonConverter", "key.converter=com.example.MyConverter",
		"value.converter=org.apache.kafka.connect.json.JsonConverter", "value.converter=com.example.MyConverter",
	).Replace(pgChain(tombstoneFilter))
	res = runReal(t, "pg.properties", unknown, realFilter(), true)
	is.True(!res.OK)

	// No chain: the connector is written in Debezium-compatible output mode,
	// whose encoder writes the default as the converter does, so there is no
	// "Conduit writes NULL" note at all (#3682).
	res = runPG(t, pgChain(""), true)
	for _, n := range res.Report.Connectors[0].Notes {
		is.True(!strings.HasSuffix(n.Rule, "/notes/replace-null-with-default"))
	}
	is.Equal(entryFor(res.Report.Connectors[0], "transforms").Code, "") // no transforms key at all
}

// dbzEngine is the production shared rules plus the example source class with
// two extra keys: one writes the Kafka destination's topic, one writes the
// source's debezium.enabled, the setting the Debezium output mode follows.
func dbzEngine(t *testing.T) *rules.Engine {
	t.Helper()
	fs := fstest.MapFS{}
	for name, path := range map[string]string{"shared.yaml": "../rules/data/shared.yaml", "example.yaml": "../rules/testdata/valid/example-source.yaml"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == "example.yaml" {
			b = append(b, []byte("  - key: example.topic\n    status: translated\n    emit: {kind: setting, side: destination, name: topic}\n    diff: behavior\n"+
				"  - key: example.dbz\n    status: translated\n    emit: {kind: setting, side: source, name: debezium.enabled}\n    diff: behavior\n")...)
		}
		fs[name] = &fstest.MapFile{Data: b}
	}
	e, err := rules.Load(fs)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// TestSMT_DebeziumOutput_NeedsNamedAcceptance: in Debezium-compatible output
// mode the encoder works from the source's schema, so an SMT that changes the
// value (a reshaping field.exclude) or the topic is refused with
// kc.smt_debezium_output, and --accept-gaps alone does not accept it. A
// transform that changes neither (a filter) still translates.
func TestSMT_DebeziumOutput_NeedsNamedAcceptance(t *testing.T) {
	const code = "kc.smt_debezium_output"
	run := func(dbz string, chain string, accept bool, codes ...string) Result {
		t.Helper()
		res, err := Run(context.Background(), dbzEngine(t), withValidator(Request{
			Inputs:         []kcmigrate.Input{in("c.properties", smtBase+dbz+chain)},
			ConduitVersion: "v", Translators: smttest.Registry(), AcceptGaps: accept, AcceptCodes: codes,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	chains := map[string]string{
		"value reshape": "transforms=s\ntransforms.s.type=" + smttest.Split + "$Value\ntransforms.s.a=x\n",
		"topic rewrite": "transforms=r\ntransforms.r.type=" + smttest.Route + "\n",
	}
	for name, chain := range chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := run("example.dbz=true\n", chain, true)
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			is.Equal(entryFor(rc, "transforms").Code, code)
			is.True(len(gapCodes(res, "transforms")) == 0)
			is.True(!strings.Contains(file(res, "pipelines/c.yaml"), "processors:"))

			res = run("example.dbz=true\n", chain, false, code) // a name alone accepts nothing
			is.True(!res.OK)

			res = run("example.dbz=true\n", chain, true, code)
			is.True(res.OK)
			is.Equal(gapCodes(res, "transforms"), []string{code})
			is.True(!strings.Contains(file(res, "pipelines/c.yaml"), "processors:"))

			// The same chain without the output mode translates.
			res = run("", chain, false)
			is.True(res.OK)
		})
	}

	is := is.New(t)
	res := run("example.dbz=true\n", "transforms=d\ntransforms.d.type="+smttest.Drop+"\n", false)
	is.True(res.OK) // a filter changes no key, value or topic
	is.True(strings.Contains(file(res, "pipelines/c.yaml"), "plugin: filter"))
}
