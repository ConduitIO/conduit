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
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

// The tests here run the translators Builtin ships (Filter, TopicNameMatches,
// HasHeaderKey, RecordIsTombstone, RegexRouter) through the production rules,
// as opposed to the fixture translators of smt_accept_test.go. They hold the
// guards of A-2 and A-3 against the real chains: a chain that translates is
// still blocked on MySQL, with the converter default on, and in Debezium
// output mode, under plain --accept-gaps.

const (
	routeChain = "transforms=f,r\ntransforms.f.type=org.apache.kafka.connect.transforms.Filter\ntransforms.f.predicate=p\n" +
		"transforms.r.type=org.apache.kafka.connect.transforms.RegexRouter\ntransforms.r.regex=(.*)\ntransforms.r.replacement=cdc.$1\n" +
		"predicates=p\npredicates.p.type=org.apache.kafka.connect.transforms.predicates.TopicNameMatches\npredicates.p.pattern=shop\\..*\n"
	filterChain = "transforms=f\ntransforms.f.type=org.apache.kafka.connect.transforms.Filter\ntransforms.f.predicate=p\n" +
		"predicates=p\npredicates.p.type=org.apache.kafka.connect.transforms.predicates.TopicNameMatches\npredicates.p.pattern=shop\\..*\n"
)

// TestSMT_Builtin_MySQLChainStaysBlocking: the same Filter and RegexRouter
// chain that translates on Debezium Postgres is refused on Debezium MySQL,
// whose tombstone and NULL behaviour no oracle suite covers, and plain
// --accept-gaps does not accept it. The MySQL output-shape note is named in
// every run so the chain is the only thing left to accept.
func TestSMT_Builtin_MySQLChainStaysBlocking(t *testing.T) {
	const code = "kc.smt_class_unverified"
	is := is.New(t)
	cfg := mysqlBase + "database.include.list=shop\ndatabase.ssl.mode=disabled\ntable.include.list=shop.orders\n" + routeChain

	res := runReal(t, "my.properties", cfg, nil, true, shapeCode)
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.Equal(entryFor(rc, "transforms").Code, code)
	is.Equal(entryFor(rc, "transforms.f.type").Code, code)
	is.Equal(entryFor(rc, "predicates.p.type").Code, code)
	is.True(len(gapCodes(res, "transforms")) == 0)
	is.True(!strings.Contains(file(res, "pipelines/my.yaml"), "plugin: filter"))

	res = runReal(t, "my.properties", cfg, nil, true, shapeCode, code)
	is.True(res.OK)
	is.Equal(gapCodes(res, "transforms"), []string{code})
	is.True(!strings.Contains(file(res, "pipelines/my.yaml"), "processors:")) // runs without the chain
}

// TestSMT_Builtin_ConverterDefaultStaysBlocking: a Filter chain on Debezium
// Postgres translates, and with a JsonConverter at its default
// (replace.null.with.default=true) it is still blocking, and plain
// --accept-gaps leaves it so; with both converters keeping NULL nothing
// blocks beyond the connector's own findings.
func TestSMT_Builtin_ConverterDefaultStaysBlocking(t *testing.T) {
	const code = "kc.smt_converter_default"
	is := is.New(t)

	res := runPG(t, pgChain(filterChain), true) // plain --accept-gaps
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.Equal(entryFor(rc, "transforms").Code, code)
	is.Equal(entryFor(rc, "transforms.f.type").Status, kcmigrate.StatusTranslated)
	is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "plugin: filter"))
	is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "status: running"))
	is.Equal(len(gapCodes(res, "transforms")), 0)

	res = runPG(t, pgChain(filterChain), false, code) // a name alone accepts nothing
	is.True(!res.OK)
	res = runPG(t, pgChain(filterChain), true, code)
	is.True(res.OK)
	is.Equal(gapCodes(res, "transforms"), []string{code})

	res = runPG(t, pgChain(keepNull+filterChain), true)
	is.True(res.OK)
	is.Equal(entryFor(res.Report.Connectors[0], "transforms").Status, kcmigrate.StatusTranslated)
}

// TestSMT_Builtin_DebeziumOutputStaysBlocking: in Debezium-compatible output
// mode the encoder works from the source's schema, so the RegexRouter, which
// changes the topic, is refused with kc.smt_debezium_output and plain
// --accept-gaps does not accept it; the Filter changes nothing and
// translates. The production Postgres source never sets debezium.enabled in
// this version, so the output mode is driven through the example source of
// dbzEngine, with the real translators marked Supported for its class.
func TestSMT_Builtin_DebeziumOutputStaysBlocking(t *testing.T) {
	const code = "kc.smt_debezium_output"
	run := func(dbz, chain string, accept bool, codes ...string) Result {
		t.Helper()
		reg := smt.Builtin()
		reg.AssumeSupported = true // the example class is not a verified connector
		res, err := Run(context.Background(), dbzEngine(t), withValidator(Request{
			Inputs:         []kcmigrate.Input{in("c.properties", smtBase+dbz+chain)},
			ConduitVersion: "v", Translators: reg, AcceptGaps: accept, AcceptCodes: codes,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	is := is.New(t)
	res := run("example.dbz=true\n", routeChain, true)
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.Equal(entryFor(rc, "transforms").Code, code)
	is.Equal(entryFor(rc, "transforms.r.type").Code, code)
	is.True(!strings.Contains(file(res, "pipelines/c.yaml"), "processors:"))
	is.True(len(gapCodes(res, "transforms")) == 0)

	res = run("example.dbz=true\n", routeChain, false, code) // a name alone accepts nothing
	is.True(!res.OK)
	res = run("example.dbz=true\n", routeChain, true, code)
	is.True(res.OK)
	is.Equal(gapCodes(res, "transforms"), []string{code})

	res = run("example.dbz=true\n", filterChain, false) // a filter changes no key, value or topic
	is.True(res.OK)
	is.True(strings.Contains(file(res, "pipelines/c.yaml"), "plugin: filter"))

	res = run("", routeChain, false) // without the output mode the router translates
	is.True(res.OK)
}

// TestSMT_Builtin_PostgresTopic: on Debezium Postgres the topic of a record is
// <topic.prefix>.<schema>.<table>, known only when table.include.list
// translated to one schema and topic.prefix, topic.delimiter and the naming
// strategy leave the default. The router writes it to the Kafka destination's
// topic, the chain starts with the topic guard, and any other configuration
// refuses every SMT that reads the topic, with the reason.
func TestSMT_Builtin_PostgresTopic(t *testing.T) {
	is := is.New(t)
	res := runPG(t, pgChain(keepNull+routeChain), false, "kc.smt_unsupported")
	rc := res.Report.Connectors[0]
	is.Equal(entryFor(rc, "transforms").Status, kcmigrate.StatusTranslated)
	p := file(res, "pipelines/orders-cdc.yaml")
	checkPipeline(t, p)
	for _, want := range []string{"id: smt-topic-guard", "plugin: error", "id: smt-f", "plugin: filter", `printf "shop.public.%s"`, "regexReplaceAll"} {
		is.True(strings.Contains(p, want)) // want in pipeline
	}
	is.True(strings.Index(p, "smt-topic-guard") < strings.Index(p, "smt-f"))
	is.Equal(entryFor(rc, "transforms.f.type").Target.ConfigPath, "/pipelines/0/connectors/0/processors/1") // past the guard

	// A Filter with no topic predicate reads no topic: no guard.
	res = runPG(t, pgChain(keepNull+"transforms=f\ntransforms.f.type=org.apache.kafka.connect.transforms.Filter\n"), false)
	is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "smt-topic-guard"))

	for name, tt := range map[string]struct{ mutate func(string) string }{
		"no table.include.list": {func(s string) string { return strings.Replace(s, "table.include.list=public.orders\n", "", 1) }},
		"no topic.prefix":       {func(s string) string { return strings.Replace(s, "topic.prefix=shop\n", "", 1) }},
		"topic.delimiter":       {func(s string) string { return s + "topic.delimiter=_\n" }},
		"naming strategy":       {func(s string) string { return s + "topic.naming.strategy=com.example.Strategy\n" }},
		"prefix reference": {func(s string) string {
			return strings.Replace(s, "topic.prefix=shop\n", "topic.prefix=${env:PFX}\n", 1)
		}},
		"prefix character": {func(s string) string { return strings.Replace(s, "topic.prefix=shop\n", "topic.prefix=sh op\n", 1) }},
	} {
		t.Run(name, func(t *testing.T) {
			res := runPG(t, tt.mutate(pgChain(keepNull+routeChain)), true)
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			e := entryFor(rc, "transforms.r.type")
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			is.Equal(e.Code, "kc.smt_unsupported")
			is.True(e.Blocking)
			is.True(strings.Contains(e.Reason, "topic"))
			is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "processors:"))
		})
	}
}

// TestSMT_Builtin_S3Sink: on an S3 sink a Filter with TopicNameMatches and
// HasHeaderKey translates (the topic and the headers come from the Kafka
// source), RecordIsTombstone is refused (the source cannot tell a null value
// from an empty one), and RegexRouter is refused: the S3 destination has no
// topic setting. A refused chain is not accepted by plain --accept-gaps.
func TestSMT_Builtin_S3Sink(t *testing.T) {
	is := is.New(t)
	sink := func(chain string, accept bool, codes ...string) (Result, string) {
		t.Helper()
		res := runReal(t, "sink.properties", s3SinkBase+chain, nil, accept, codes...)
		return res, file(res, "pipelines/orders-sink.yaml")
	}
	res, p := sink("transforms=f,g\ntransforms.f.type=org.apache.kafka.connect.transforms.Filter\ntransforms.f.predicate=t\n"+
		"transforms.g.type=org.apache.kafka.connect.transforms.Filter\ntransforms.g.predicate=h\ntransforms.g.negate=true\n"+
		"predicates=t,h\npredicates.t.type=org.apache.kafka.connect.transforms.predicates.TopicNameMatches\npredicates.t.pattern=audit-.*\n"+
		"predicates.h.type=org.apache.kafka.connect.transforms.predicates.HasHeaderKey\npredicates.h.name=tenant\n", false)
	is.Equal(entryFor(res.Report.Connectors[0], "transforms").Status, kcmigrate.StatusTranslated)
	is.Equal(strings.Count(p, "plugin: filter"), 2)
	is.True(!strings.Contains(p, "smt-topic-guard"))

	for name, chain := range map[string]string{
		"RecordIsTombstone": "transforms=f\ntransforms.f.type=org.apache.kafka.connect.transforms.Filter\ntransforms.f.predicate=t\n" +
			"predicates=t\npredicates.t.type=org.apache.kafka.connect.transforms.predicates.RecordIsTombstone\n",
		"RegexRouter": "transforms=r\ntransforms.r.type=org.apache.kafka.connect.transforms.RegexRouter\ntransforms.r.regex=a\ntransforms.r.replacement=b\n",
	} {
		res, p := sink(chain, true) // plain --accept-gaps
		is.True(!res.OK)
		rc := res.Report.Connectors[0]
		is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
		is.Equal(entryFor(rc, "transforms").Code, "kc.smt_unsupported")
		is.True(!strings.Contains(p, "processors:"))
		is.True(len(gapCodes(res, "transforms")) == 0)
		_ = name
	}
	res, _ = sink("transforms=r\ntransforms.r.type=org.apache.kafka.connect.transforms.RegexRouter\ntransforms.r.regex=a\ntransforms.r.replacement=b\n", true)
	is.Equal(entryFor(res.Report.Connectors[0], "transforms.r.type").Code, "kc.target_capability_missing")
}
