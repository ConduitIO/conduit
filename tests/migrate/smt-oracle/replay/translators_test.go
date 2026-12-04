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

package replay

// The translator gate (SMT pack design decision 21): every chain of every
// oracle suite is migrated with the shipped translators on each connector
// class that has a verified reference, and
//
//   - a chain that translates must be in the verified lists below, and is
//     replayed through the processors migrate emitted over the committed
//     input records and diffed against the committed Kafka Connect output;
//   - every other chain must be refused, so no SMT ships without its diff.
//
// The committed goldens were captured with Kafka Connect 4.2.0 and Debezium
// 3.7.0.Final (goldens/provenance.json) against fixtures at postgres
// connector v0.21.0. This gate replays them; it does not re-capture
// (A-1, ConduitIO/conduit#3556).

import (
	"bytes"
	"context"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-kafka/destination"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	provyaml "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	smtoracle "github.com/conduitio/conduit/tests/migrate/smt-oracle"
	"github.com/goccy/go-json"
)

// debeziumBase is the Debezium Postgres connector of the oracle capture
// (capture.sh): topic prefix dbz, the fixture tables in schema public, and
// JsonConverters that keep NULLs.
var debeziumBase = map[string]string{
	"connector.class":                           "io.debezium.connector.postgresql.PostgresConnector",
	"database.hostname":                         "postgres.internal.example",
	"database.port":                             "5432",
	"database.user":                             "postgres",
	"database.password":                         "PLACEHOLDER",
	"database.dbname":                           "smt",
	"plugin.name":                               "pgoutput",
	"topic.prefix":                              "dbz",
	"table.include.list":                        "public.items,public.a,public.ab,public.strict,public.toast,public.noschema",
	"key.converter":                             "org.apache.kafka.connect.json.JsonConverter",
	"key.converter.schemas.enable":              "false",
	"key.converter.replace.null.with.default":   "false",
	"value.converter":                           "org.apache.kafka.connect.json.JsonConverter",
	"value.converter.schemas.enable":            "false",
	"value.converter.replace.null.with.default": "false",
}

// s3Base is an S3 sink reading raw bytes, whose chain runs on the
// destination after the Kafka source.
var s3Base = map[string]string{
	"connector.class": "io.confluent.connect.s3.S3SinkConnector",
	"topics":          "t",
	"s3.bucket.name":  "example-b",
	"key.converter":   "org.apache.kafka.connect.converters.ByteArrayConverter",
	"value.converter": "org.apache.kafka.connect.converters.ByteArrayConverter",
}

// mirrorBase is a MirrorMaker source connector.
var mirrorBase = map[string]string{
	"connector.class":                  "org.apache.kafka.connect.mirror.MirrorSourceConnector",
	"key.converter":                    "org.apache.kafka.connect.converters.ByteArrayConverter",
	"value.converter":                  "org.apache.kafka.connect.converters.ByteArrayConverter",
	"header.converter":                 "org.apache.kafka.connect.converters.ByteArrayConverter",
	"source.cluster.alias":             "source",
	"target.cluster.alias":             "target",
	"source.cluster.bootstrap.servers": "source-kafka-bootstrap.internal.example:9092",
	"target.cluster.bootstrap.servers": "target-kafka-bootstrap.internal.example:9092",
	"topics":                           "basicuserdata",
}

// verified are the oracle chains that translate, by suite and run, with
// where their diff is: filterRuns for the Filter and predicate chains
// (replayed on an S3 sink, TestTranslators_FilterOnS3Sink) and routerRuns
// for the RegexRouter chains (the emitted topic template is evaluated on each
// record, TestTranslators_RegexRouterTopics). A chain that translates on any
// connector class and is in neither list fails TestTranslators_EveryOtherChainIsRefused.
var (
	filterRuns = map[string]map[string]bool{
		"filter-predicates": {
			"filter-no-predicate": true, "topic-matches": true, "topic-matches-negate": true,
			"topic-matches-bare-pattern": true, "topic-matches-alternation": true,
			"has-header-key": true, "has-header-key-negate": true,
		},
		"regexrouter-unicode": {"predicate-ci": true, "predicate-alt": true},
	}
	routerRuns = map[string]map[string]bool{
		"regexrouter": {
			"swap-groups": true, "digits": true, "prefix-only-pattern": true, "constant-replacement": true,
			"escaped-dollar": true, "whole-topic-group0": true, "optional-group-unmatched": true,
			"alt-short-first": true, "alt-long-first": true, "alt-grouped": true, "lazy-quantifier": true,
			"star-quantifier": true, "anchored-explicitly": true, "case-insensitive-flag": true,
		},
		"regexrouter-unicode": {
			"ci-ascii": true, "class-ascii": true, "dot": true, "alt-short-first": true, "alt-long-first": true,
			"lazy": true, "greedy-group": true,
		},
	}
)

// debeziumRuns are the oracle chains of the Debezium Postgres source suites
// that translate, each replayed over every captured change and diffed against
// Kafka Connect in TestTranslators_DebeziumChains: the unwrap points
// (ExtractNewRecordState and ExtractField of after, with
// replace.null.with.default=false), ReplaceField exclude and rename after an
// unwrap, and RegexRouter ahead of an unwrap. Their topic is compared too.
// Every other chain of these suites is refused: RecordIsTombstone after an
// unwrap, the other delete modes and options, ExtractField of a column,
// renames that swap, envelope-position reshapes, and the unwrap with its
// option left at the default.
var debeziumRuns = map[string]map[string]bool{
	"pg-unwrap": {"defaults-enrs-null-false": true},
	"pg-envelope": {
		"extract-after": true, "value-to-key-after-unwrap-name": true,
	},
	"pg-reshape": {
		"exclude": true, "rename-defaulted-column-false": true,
		"hoist": true, "insert-static-new": true, "insert-static-onto-existing": true,
		"insert-static-onto-defaulted-existing": true, "insert-topic": true,
		"value-to-key": true, "value-to-key-two-fields": true,
		"regexrouter-alternation": true, "regexrouter-lazy": true, "regexrouter-table-to-topic": true,
	},
}

// sameChainAs lists the pg-sink-default-converter runs whose chain is the
// SMT configuration of a debeziumRuns chain: that suite replays them over
// what a worker with converters at their default wrote (the column default
// already on the wire, which the translation's converter refusal is about),
// so it holds no input for a Debezium source chain. The translation depends
// on the configuration alone, and the test checks the configurations match.
var sameChainAs = map[string][2]string{
	"pg-sink-default-converter/defaults-enrs-null-false": {"pg-unwrap", "defaults-enrs-null-false"},
	"pg-sink-default-converter/exclude":                  {"pg-reshape", "exclude"},
	"pg-sink-default-converter/rename-defaulted-column":  {"pg-reshape", "rename-defaulted-column-false"},
	"pg-sink-default-converter/hoist":                    {"pg-reshape", "hoist"},
}

// classExpectation says, per connector class, which verified chains are
// expected to translate there: a chain translates only where its predicates
// and topic are defined. Everything not listed must be refused.
type classExpectation struct {
	name string
	base map[string]string
	// plainFilter: a Filter with no predicate translates; topicPredicates:
	// a TopicNameMatches predicate does; headers: HasHeaderKey does; routers:
	// a RegexRouter does.
	plainFilter, topicPredicates, headers, routers bool
	// debezium: the Debezium chains of debeziumRuns translate.
	debezium bool
}

var classes = []classExpectation{
	// Debezium Postgres: T is defined (table.include.list in one schema and a
	// topic.prefix); HasHeaderKey is refused on a source chain.
	{name: "debezium-postgres", base: debeziumBase, topicPredicates: true, routers: true, plainFilter: true, debezium: true},
	// S3 sink: T is the Kafka topic; the S3 destination has no topic setting,
	// so every router is refused.
	{name: "s3-sink", base: s3Base, topicPredicates: true, headers: true, plainFilter: true},
	// MirrorMaker: T is undefined (decision 20) and its headers are not
	// carried; only a Filter without a predicate translates.
	{name: "kafka-mirror", base: mirrorBase, plainFilter: true},
}

// TestTranslators_EveryOtherChainIsRefused runs every chain of every oracle
// suite through migrate on every connector class above. A chain translates
// exactly when it is verified (filterRuns, routerRuns) and the class defines
// what it reads; anything else, an SMT with no translator, a predicate no
// diff covers, a chain that mixes both, must be refused with kc.smt_*.
func TestTranslators_EveryOtherChainIsRefused(t *testing.T) {
	names, err := smtoracle.Names()
	if err != nil {
		t.Fatal(err)
	}
	translated, refused := 0, 0
	for _, cl := range classes {
		for _, suiteName := range names {
			cases, err := smtoracle.LoadCases(suiteName)
			if err != nil {
				t.Fatal(err)
			}
			for _, run := range cases.Runs {
				t.Run(cl.name+"/"+suiteName+"/"+run.Run, func(t *testing.T) {
					res, _ := migrateChain(t, cl.base, run)
					got := chainTranslated(t, res)
					want := cl.expect(suiteName, run)
					switch {
					case got && !want:
						t.Fatalf("the chain translates on %s but has no oracle diff (or its inputs are undefined there); add its case to filterRuns/routerRuns and replay it, or refuse it", cl.name)
					case !got && want:
						t.Fatalf("expected the chain to translate on %s, it was refused:\n%s", cl.name, refusalReasons(res))
					case got:
						translated++
					default:
						refused++
					}
				})
			}
		}
	}
	if translated == 0 || refused == 0 {
		t.Fatalf("the gate saw %d translated and %d refused chains", translated, refused)
	}
}

// expect says whether run translates on the class.
func (cl classExpectation) expect(suite string, run smtoracle.InputRun) bool {
	if debeziumRuns[suite][run.Run] || sameChainAs[suite+"/"+run.Run] != ([2]string{}) {
		return cl.debezium
	}
	if filterRuns[suite][run.Run] {
		switch {
		case hasPredicate(run, "HasHeaderKey"):
			return cl.headers
		case hasPredicate(run, "TopicNameMatches"):
			return cl.topicPredicates
		default:
			return cl.plainFilter
		}
	}
	if routerRuns[suite][run.Run] {
		return cl.routers
	}
	return false
}

func hasPredicate(run smtoracle.InputRun, class string) bool {
	for _, p := range run.Predicates {
		if p.Type == class {
			return true
		}
	}
	return false
}

// TestTranslators_FilterOnS3Sink replays the Filter and predicate chains on
// an S3 sink, whose chain runs after the Kafka source. The Conduit records
// are built from the oracle's input records as the Kafka source (v0.18.0,
// not mirror mode) reads them: the topic in opencdc.collection, each header
// as kafka.header.<name> (a null value as ""), raw key and value. Filters do
// not touch the key or value, so the outcome and the topic are compared:
// every record the chain drops, Kafka Connect drops, and the other way round.
func TestTranslators_FilterOnS3Sink(t *testing.T) { //nolint:gocyclo // one pass per oracle suite and run, with the gate's cases spelled out
	// Kafka accepts only letters, digits, '.', '_' and '-' in a topic name,
	// which the regex translation relies on (regex.go). The oracle's
	// hand-written records include names Kafka rejects; on those RE2's (?i)
	// also folds the Kelvin sign, which Java does not. They are listed here,
	// so the set cannot grow unnoticed.
	knownIllegalTopic := map[string]bool{"regexrouter-unicode/predicate-ci/kelvin": true}
	compared := 0
	for suiteName, runs := range filterRuns {
		cases, err := smtoracle.LoadCases(suiteName)
		if err != nil {
			t.Fatal(err)
		}
		suite, err := smtoracle.Load(suiteName)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range cases.Runs {
			if !runs[run.Run] {
				continue
			}
			t.Run(suiteName+"/"+run.Run, func(t *testing.T) {
				res, pipe := migrateChain(t, s3Base, run)
				if !chainTranslated(t, res) {
					t.Fatalf("expected the chain to translate, it was refused:\n%s", refusalReasons(res))
				}
				steps, _ := chainOf(t, pipe, 1)
				if len(steps) == 0 {
					t.Fatal("the chain emitted no processor")
				}
				inputs, err := cases.RecordsFor(run.Run)
				if err != nil {
					t.Fatal(err)
				}
				recs := make([]opencdc.Record, len(inputs))
				for i, in := range inputs {
					recs[i] = kafkaSourceRecord(t, in)
				}
				r, err := New(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				outs, err := r.Run(context.Background(), steps, recs)
				if err != nil {
					t.Fatal(err)
				}
				for i, in := range inputs {
					res, ok := suite.Find(run.Run, in.Name)
					if !ok {
						t.Fatalf("no golden for %s", in.Name)
					}
					got := ViewRecord
					switch {
					case outs[i].Err != nil:
						got = ViewError
					case outs[i].Filtered:
						got = ViewDropped
					}
					compared++
					differs := got != res.Result || (got == ViewRecord && res.Output.Topic != in.Topic)
					key := suiteName + "/" + run.Run + "/" + in.Name
					switch {
					case differs && knownIllegalTopic[key]:
						t.Logf("%s: known difference on a topic name Kafka rejects (%q)", in.Name, in.Topic)
					case differs:
						t.Errorf("%s: Kafka Connect %s, Conduit %s", in.Name, res.Result, got)
					case knownIllegalTopic[key]:
						t.Errorf("%s: listed as a known difference but agrees; remove it from the list", in.Name)
					}
				}
			})
		}
	}
	if compared == 0 {
		t.Fatal("no record was compared")
	}
}

// TestTranslators_FilterNeedsItsPredicate is the negative control for the
// replay above: the same chain with its condition removed drops every
// record, and the replay must report the records Kafka Connect keeps.
func TestTranslators_FilterNeedsItsPredicate(t *testing.T) {
	cases, err := smtoracle.LoadCases("filter-predicates")
	if err != nil {
		t.Fatal(err)
	}
	suite, err := smtoracle.Load("filter-predicates")
	if err != nil {
		t.Fatal(err)
	}
	var run smtoracle.InputRun
	for _, r := range cases.Runs {
		if r.Run == "topic-matches" {
			run = r
		}
	}
	_, pipe := migrateChain(t, s3Base, run)
	steps, _ := chainOf(t, pipe, 1)
	if len(steps) != 1 || steps[0].Condition == "" {
		t.Fatalf("expected one conditional filter, got %+v", steps)
	}
	steps[0].Condition = ""
	inputs, _ := cases.RecordsFor(run.Run)
	recs := make([]opencdc.Record, len(inputs))
	for i, in := range inputs {
		recs[i] = kafkaSourceRecord(t, in)
	}
	r, err := New(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	outs, err := r.Run(context.Background(), steps, recs)
	if err != nil {
		t.Fatal(err)
	}
	wrong := 0
	for i, in := range inputs {
		res, _ := suite.Find(run.Run, in.Name)
		if outs[i].Filtered && res.Result == ViewRecord {
			wrong++
		}
	}
	if wrong == 0 {
		t.Fatal("dropping the condition changed no outcome; the replay cannot tell a Filter from a conditional Filter")
	}
}

// TestTranslators_RegexRouterTopics checks the RegexRouter translation
// against every hand-written router golden. The chain is translated for a
// Kafka-to-Kafka sink environment directly (the topic is the record's
// opencdc.collection; no shipped connector class has a topic setting and a
// Kafka topic as input together, except Debezium Postgres, whose topic is
// checked against real Debezium topics in TestTranslators_PostgresTopic), and
// the topic template it ends with is evaluated by the Kafka destination's own
// code on each record.
func TestTranslators_RegexRouterTopics(t *testing.T) { //nolint:gocyclo // one pass per oracle suite and run, with the gate's cases spelled out
	refused := map[string]string{
		"regexrouter/missing-group": "refers to a group the pattern does not have",
		// Java's (?u) turns Unicode case folding on; RE2 has no such flag.
		"regexrouter-unicode/ci-unicode-case": "is not translated",
		// A non-ASCII literal: RE2's (?i) would fold it onto ASCII.
		"regexrouter-unicode/ci-kelvin-literal": "not printable ASCII",
	}
	knownIllegalTopic := map[string]bool{
		// (?i)k: RE2 also matches the Kelvin sign, Java does not; Kafka
		// rejects that topic name.
		"regexrouter-unicode/ci-ascii/kelvin": true,
	}
	env := smt.Env{
		Scope: rules.ScopeSink, Source: "builtin:kafka", Destination: "builtin:kafka",
		Topic:         `{{ index .Metadata "opencdc.collection" }}`,
		ProcessorPath: "/pipelines/0/connectors/1/processors",
		KeyShape:      smt.ShapeRaw, ValueShape: smt.ShapeRaw, Supported: true,
	}
	engine, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	data, err := smt.BuiltinData()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, suiteName := range []string{"regexrouter", "regexrouter-unicode"} {
		cases, err := smtoracle.LoadCases(suiteName)
		if err != nil {
			t.Fatal(err)
		}
		suite, err := smtoracle.Load(suiteName)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range cases.Runs {
			if isFilterChain(run) {
				continue // replayed in TestTranslators_FilterOnS3Sink
			}
			t.Run(suiteName+"/"+run.Run, func(t *testing.T) {
				c := kcmigrate.Connector{Name: "c", Class: s3Base["connector.class"], File: "c.json"}
				cfg := chainConfig(run)
				for _, k := range sortedKeys(cfg) {
					c.Config = append(c.Config, kcmigrate.KV{Key: k, Value: kcmigrate.NewValue(cfg[k])})
				}
				ds := engine.Classify(c).Decisions
				out, err := smt.Apply(data, smt.Builtin(), env, ds)
				if err != nil {
					t.Fatal(err)
				}
				typeEntry := entryOf(ds, "transforms.r.type")
				if why, ok := refused[suiteName+"/"+run.Run]; ok {
					if routerRuns[suiteName][run.Run] {
						t.Fatalf("%s is listed as refused and as verified", run.Run)
					}
					if typeEntry.Status != kcmigrate.StatusUnsupported || !strings.Contains(entryOf(ds, "transforms.r.regex").Reason+entryOf(ds, "transforms.r.replacement").Reason+typeEntry.Reason, why) {
						t.Fatalf("expected a refusal mentioning %q, got %+v", why, typeEntry)
					}
					return
				}
				if !routerRuns[suiteName][run.Run] {
					t.Fatalf("%s/%s is neither refused nor verified in this test", suiteName, run.Run)
				}
				if typeEntry.Status != kcmigrate.StatusTranslated || !out.TopicChanged {
					t.Fatalf("expected the router to translate: %+v", typeEntry)
				}
				inputs, err := cases.RecordsFor(run.Run)
				if err != nil {
					t.Fatal(err)
				}
				for _, in := range inputs {
					res, ok := suite.Find(run.Run, in.Name)
					if !ok {
						t.Fatalf("no golden for %s", in.Name)
					}
					key := suiteName + "/" + run.Run + "/" + in.Name
					if res.Result != smtoracle.ResultRecord {
						t.Errorf("%s: Kafka Connect %s; the translated router never fails a record", in.Name, res.Result)
						continue
					}
					got := evalTopic(t, out.Topic, kafkaSourceRecord(t, in))
					checked++
					switch {
					case got != res.Output.Topic && knownIllegalTopic[key]:
						t.Logf("%s: known difference on a topic name Kafka rejects (%q): Kafka Connect %q, Conduit %q", in.Name, in.Topic, res.Output.Topic, got)
					case got != res.Output.Topic:
						t.Errorf("%s (%q): Kafka Connect %q, Conduit %q", in.Name, in.Topic, res.Output.Topic, got)
					case knownIllegalTopic[key]:
						t.Errorf("%s: listed as a known difference but agrees; remove it from the list", in.Name)
					}
				}
			})
		}
	}
	if checked == 0 {
		t.Fatal("no router topic was compared")
	}
}

// TestTranslators_PostgresTopic checks the topic of a Debezium Postgres
// chain against what real Debezium wrote: for every change of the captured
// workload, the topic template migrate derives from topic.prefix, the
// schema of table.include.list and the record's opencdc.collection must
// equal the topic of the Debezium message for the same change. A router
// whose regex matches everything and keeps the topic exposes it.
func TestTranslators_PostgresTopic(t *testing.T) {
	pairs, err := smtoracle.Pairs()
	if err != nil {
		t.Fatal(err)
	}
	events, err := smtoracle.DebeziumEvents()
	if err != nil {
		t.Fatal(err)
	}
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	topics := map[string]string{}
	for _, e := range events {
		topics[e.Name] = e.Topic
	}
	run := smtoracle.InputRun{Run: "identity", Chain: []smtoracle.Transform{{Alias: "r", Type: "RegexRouter", Config: map[string]string{"regex": ".*", "replacement": "$0"}}}}
	res, pipe := migrateChain(t, debeziumBase, run)
	if !chainTranslated(t, res) {
		t.Fatalf("the router was refused:\n%s", refusalReasons(res))
	}
	steps, topic := chainOf(t, pipe, 0)
	if topic == "" {
		t.Fatal("the destination topic is not a template")
	}
	// The router reads the topic, so the chain starts with the guard.
	if len(steps) != 1 || steps[0].Plugin != "builtin:error" {
		t.Fatalf("expected the topic guard alone, got %+v", steps)
	}
	outs, err := newReplayer(t).Run(context.Background(), steps, recs)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pairs {
		want := topics[p.Debezium]
		if want == "" {
			t.Fatalf("no Debezium topic for %s", p.Debezium)
		}
		if outs[p.Conduit].Err != nil {
			t.Errorf("%s: the topic guard failed a record of a configured table: %v", p.Debezium, outs[p.Conduit].Err)
			continue
		}
		if got := evalTopic(t, topic, recs[p.Conduit]); got != want {
			t.Errorf("%s: Debezium wrote %q, the Conduit topic is %q", p.Debezium, want, got)
		}
	}

	// A record of a table the tables setting does not name carries
	// <schema>.<table>, whose Kafka Connect topic is unknown: the guard fails
	// it before it reaches any topic.
	stray := opencdc.Record{Operation: opencdc.OperationCreate, Metadata: opencdc.Metadata{}, Key: opencdc.RawData("k"), Payload: opencdc.Change{After: opencdc.RawData("v")}}
	stray.Metadata.SetCollection("other.items")
	got, err := newReplayer(t).Run(context.Background(), steps, []opencdc.Record{stray})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Err == nil {
		t.Fatal("a record of a table outside table.include.list was not failed by the topic guard")
	}

	// A chain that does not read the topic needs no guard.
	filterOnly := smtoracle.InputRun{Run: "f", Chain: []smtoracle.Transform{{Alias: "f", Type: "Filter"}}}
	_, fpipe := migrateChain(t, debeziumBase, filterOnly)
	fsteps, _ := chainOf(t, fpipe, 0)
	if len(fsteps) != 1 || fsteps[0].Plugin != "builtin:filter" {
		t.Fatalf("expected the filter alone, got %+v", fsteps)
	}
}

// legalTopic is Kafka's topic name alphabet.
var legalTopic = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,249}$`)

func init() {
	// The known differences above must stay on names Kafka rejects.
	for _, name := range []string{"kelvin-K"} {
		if legalTopic.MatchString(name) {
			panic(name + " is a legal topic name")
		}
	}
}

// isFilterChain reports whether a run is only Filters.
func isFilterChain(run smtoracle.InputRun) bool {
	for _, tr := range run.Chain {
		if tr.Type != "Filter" {
			return false
		}
	}
	return len(run.Chain) > 0
}

// chainConfig writes a run's chain as Kafka Connect config keys.
func chainConfig(run smtoracle.InputRun) map[string]string {
	cfg := map[string]string{}
	var aliases []string
	for _, tr := range run.Chain {
		aliases = append(aliases, tr.Alias)
		p := "transforms." + tr.Alias + "."
		cfg[p+"type"] = fullClass(tr.Type, "org.apache.kafka.connect.transforms.")
		for k, v := range tr.Config {
			cfg[p+k] = v
		}
		if tr.Predicate != "" {
			cfg[p+"predicate"] = tr.Predicate
		}
		if tr.Negate {
			cfg[p+"negate"] = "true"
		}
	}
	cfg["transforms"] = strings.Join(aliases, ",")
	if len(run.Predicates) > 0 {
		names := make([]string, 0, len(run.Predicates))
		for name, pr := range run.Predicates {
			names = append(names, name)
			p := "predicates." + name + "."
			cfg[p+"type"] = fullClass(pr.Type, "org.apache.kafka.connect.transforms.predicates.")
			for k, v := range pr.Config {
				cfg[p+k] = v
			}
		}
		sort.Strings(names)
		cfg["predicates"] = strings.Join(names, ",")
	}
	return cfg
}

func fullClass(typ, pkg string) string {
	if strings.Contains(typ, ".") {
		return typ
	}
	return pkg + typ
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// migrateChain runs migrate over base plus the run's chain and returns the
// result and the parsed pipeline.
func migrateChain(t *testing.T, base map[string]string, run smtoracle.InputRun) (migrate.Result, config.Pipeline) {
	t.Helper()
	cfg := map[string]string{}
	for k, v := range base {
		cfg[k] = v
	}
	for k, v := range chainConfig(run) {
		cfg[k] = v
	}
	in, err := json.Marshal(map[string]any{"name": "oracle", "config": cfg})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Run(context.Background(), engine, migrate.Request{
		Inputs:           []kcmigrate.Input{{Name: "oracle.json", Content: in}},
		ConduitVersion:   "test",
		RequiredSettings: func(string, string) []string { return nil },
		ValidatePipeline: func(_ string, content []byte) error {
			ps, err := provyaml.NewParser(log.Nop()).Parse(context.Background(), bytes.NewReader(content))
			if err != nil {
				return err
			}
			for _, p := range ps {
				if err := config.Validate(p); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Files {
		if strings.HasPrefix(f.Path, "pipelines/") {
			ps, err := provyaml.NewParser(log.Nop()).Parse(context.Background(), bytes.NewReader(f.Content))
			if err != nil {
				t.Fatal(err)
			}
			return res, ps[0]
		}
	}
	t.Fatal("migrate wrote no pipeline")
	return res, config.Pipeline{}
}

// chainTranslated reports whether the connector's transforms entry is
// translated, after checking that every SMT key agrees with it.
func chainTranslated(t *testing.T, res migrate.Result) bool {
	t.Helper()
	rc := res.Report.Connectors[len(res.Report.Connectors)-1]
	status := kcmigrate.Status("")
	for _, e := range rc.Entries {
		if e.Key == "transforms" {
			status = e.Status
		}
	}
	if status == "" {
		t.Fatal("no transforms entry")
	}
	for _, e := range rc.Entries {
		isChain := strings.HasPrefix(e.Key, "transforms.") || strings.HasPrefix(e.Key, "predicates")
		if isChain && status == kcmigrate.StatusTranslated && e.Status != kcmigrate.StatusTranslated {
			t.Fatalf("the chain is translated but %s is %s", e.Key, e.Status)
		}
	}
	return status == kcmigrate.StatusTranslated
}

func refusalReasons(res migrate.Result) string {
	var out []string
	for _, e := range res.Report.Connectors[len(res.Report.Connectors)-1].Entries {
		if (strings.HasPrefix(e.Key, "transforms") || strings.HasPrefix(e.Key, "predicates")) && e.Status != kcmigrate.StatusTranslated {
			out = append(out, e.Key+" ("+e.Code+"): "+e.Reason)
		}
	}
	return strings.Join(out, "\n")
}

func entryOf(ds []rules.Decision, key string) kcmigrate.Entry {
	for _, d := range ds {
		if d.KV.Key == key {
			return d.Entry
		}
	}
	return kcmigrate.Entry{}
}

// chainOf returns the processors of connector idx as replay steps, and the
// destination's topic setting when it is a template.
func chainOf(t *testing.T, p config.Pipeline, idx int) ([]Step, string) {
	t.Helper()
	var steps []Step
	for _, pr := range p.Connectors[idx].Processors {
		plugin := pr.Plugin
		if !strings.Contains(plugin, ":") {
			plugin = "builtin:" + plugin
		}
		steps = append(steps, Step{Plugin: plugin, Settings: pr.Settings, Condition: pr.Condition})
	}
	topic := ""
	for _, c := range p.Connectors {
		if c.Type == config.TypeDestination && strings.Contains(c.Settings["topic"], "{{") {
			topic = c.Settings["topic"]
		}
	}
	return steps, topic
}

// evalTopic evaluates a topic template as the Kafka destination does, or
// returns "" for no template.
func evalTopic(t *testing.T, tmpl string, r opencdc.Record) string {
	t.Helper()
	if tmpl == "" {
		return ""
	}
	static, fn, err := (&destination.Config{Topic: tmpl}).ParseTopic()
	if err != nil {
		t.Fatalf("the Kafka destination rejects the topic %q: %v", tmpl, err)
	}
	if fn == nil {
		return static
	}
	got, err := fn(r)
	if err != nil {
		t.Fatalf("topic %q: %v", tmpl, err)
	}
	return got
}

// kafkaSourceRecord builds the record the Kafka source (v0.17.0, not mirror
// mode) reads for an oracle input record.
func kafkaSourceRecord(t *testing.T, in smtoracle.InputRecord) opencdc.Record {
	t.Helper()
	md := opencdc.Metadata{}
	md.SetCollection(in.Topic)
	for _, h := range in.Headers {
		var v any
		if err := json.Unmarshal(h.Value, &v); err != nil {
			t.Fatal(err)
		}
		switch x := v.(type) {
		case nil:
			md["kafka.header."+h.Key] = ""
		case string:
			md["kafka.header."+h.Key] = x
		default:
			t.Fatalf("header %s: unsupported value %v", h.Key, v)
		}
	}
	raw := func(b json.RawMessage) opencdc.Data {
		if len(b) == 0 || string(b) == "null" {
			return opencdc.RawData(nil)
		}
		return opencdc.RawData(b)
	}
	return opencdc.Record{Operation: opencdc.OperationCreate, Metadata: md, Key: raw(in.Key), Payload: opencdc.Change{After: raw(in.Value)}}
}
