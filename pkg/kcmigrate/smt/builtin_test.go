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

package smt_test

import (
	"strings"
	"testing"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit-commons/opencdc"
	kafka "github.com/conduitio/conduit-connector-kafka"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

// The translators' behaviour on data is pinned by the oracle replay
// (tests/migrate/smt-oracle/replay/translators_test.go); these tests pin
// what they emit and every refusal path.

const (
	kc  = "org.apache.kafka.connect.transforms."
	kcp = kc + "predicates."
)

// debeziumEnv is a Debezium Postgres source chain with a known topic and the
// topic guard migrate gives it.
var debeziumEnv = smt.Env{
	Scope: rules.ScopeSource, Source: "builtin:postgres", Destination: "builtin:kafka",
	ProcessorPath: "/pipelines/0/connectors/0/processors", Supported: true,
	SchemaMode: true, KeyShape: smt.ShapeStructured, ValueShape: smt.ShapeStructured,
	Topic:             `{{ printf "dbz.public.%s" (index .Metadata "opencdc.collection") }}`,
	TopicGuard:        `not (regexMatch "^[a-z0-9_]+$" (index .Metadata "opencdc.collection"))`,
	TopicGuardMessage: "stray table",
}

// s3Env is an S3 sink chain after the Kafka source.
var s3Env = smt.Env{
	Scope: rules.ScopeSink, Source: "builtin:kafka", Destination: "builtin:s3",
	ProcessorPath: "/pipelines/0/connectors/1/processors", Supported: true,
	KeyShape: smt.ShapeRaw, ValueShape: smt.ShapeRaw,
	Topic: `{{ index .Metadata "opencdc.collection" }}`,
}

// kafkaEnv is a sink chain whose destination has a topic setting, which no
// shipped connector class has together with a Kafka topic as input; it is
// what the router's semantics are checked in.
var kafkaEnv = func() smt.Env {
	e := s3Env
	e.Destination = "builtin:kafka"
	return e
}()

func run(t *testing.T, env smt.Env, kvs ...string) (smt.Outcome, []rules.Decision) {
	t.Helper()
	return apply(t, smt.Builtin(), env, kvs...)
}

func with(chain string, kvs ...[]string) []string {
	out := []string{"transforms", chain}
	for _, k := range kvs {
		out = append(out, k...)
	}
	return out
}

func eval(t *testing.T, tmpl string, r opencdc.Record) string {
	t.Helper()
	tp, err := template.New("c").Funcs(sprig.FuncMap()).Parse(tmpl)
	if err != nil {
		t.Fatalf("%q: %v", tmpl, err)
	}
	var b strings.Builder
	if err := tp.Execute(&b, r); err != nil {
		t.Fatalf("%q: %v", tmpl, err)
	}
	return b.String()
}

func conditionTrue(t *testing.T, cond string, r opencdc.Record) bool {
	t.Helper()
	return eval(t, cond, r) == "true"
}

func topicOf(topic string) opencdc.Record {
	r := opencdc.Record{Metadata: opencdc.Metadata{}}
	r.Metadata.SetCollection(topic)
	return r
}

func TestFilter(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, s3Env, with("f", []string{"transforms.f.type", kc + "Filter"})...)
	is.Equal(got(entry(ds, "transforms.f.type")), ok)
	is.Equal(len(out.Processors), 1)
	is.Equal(out.Processors[0].Plugin, "filter")
	is.Equal(out.Processors[0].Condition, "") // no predicate: Kafka Connect drops every record
	is.True(!out.TopicChanged)
	is.Equal(len(out.Processors), 1) // a Filter reads no topic: no topic guard on Postgres either
	pg, _ := run(t, debeziumEnv, with("f", []string{"transforms.f.type", kc + "Filter"})...)
	is.Equal(len(pg.Processors), 1)

	_, ds = run(t, s3Env, with("f", []string{"transforms.f.type", kc + "Filter$Value"})...)
	is.True(strings.Contains(entry(ds, "transforms.f.type").Reason, "has no class"))
	is.Equal(got(entry(ds, "transforms.f.type")), refused)

	// An option the class does not have is unknown, never ignored.
	_, ds = run(t, s3Env, with("f", []string{"transforms.f.type", kc + "Filter", "transforms.f.mode", "x"})...)
	is.Equal(got(entry(ds, "transforms.f.mode")), unknown)
}

// TestTopicNameMatches: the condition matches the whole topic, the
// predicate negates through the transform, and a refused predicate refuses
// the transform and the chain.
func TestTopicNameMatches(t *testing.T) {
	is := is.New(t)
	chain := func(pattern string, negate bool) []string {
		kvs := []string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "p"}
		if negate {
			kvs = append(kvs, "transforms.f.negate", "true")
		}
		return with("f", kvs, []string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", pattern})
	}
	out, ds := run(t, s3Env, chain("audit-.*", false)...)
	is.Equal(got(entry(ds, "predicates.p.pattern")), ok)
	cond := out.Processors[0].Condition
	for topic, want := range map[string]bool{"audit-1": true, "audit-": true, "audit": false, "xaudit-1": false, "audit-1\n": false, "": false} {
		is.Equal(conditionTrue(t, cond, topicOf(topic)), want) // topic
	}
	negated, _ := run(t, s3Env, chain("audit-.*", true)...)
	is.True(conditionTrue(t, negated.Processors[0].Condition, topicOf("orders")))
	is.True(!conditionTrue(t, negated.Processors[0].Condition, topicOf("audit-1")))

	// On the Postgres chain the pattern sees <prefix>.<schema>.<table>, and the
	// guard comes first because the predicate read the topic.
	pg, _ := run(t, debeziumEnv, chain(`dbz\.public\.or.*`, false)...)
	is.Equal(len(pg.Processors), 2)
	is.Equal(pg.Processors[0].ID, "smt-topic-guard")
	is.Equal(pg.Processors[0].Plugin, "error")
	is.True(conditionTrue(t, pg.Processors[1].Condition, topicOf("orders")))
	is.True(!conditionTrue(t, pg.Processors[1].Condition, topicOf("items")))
	is.True(!conditionTrue(t, pg.Processors[0].Condition, topicOf("orders"))) // a configured table passes the guard
	is.True(conditionTrue(t, pg.Processors[0].Condition, topicOf("other.orders")))

	for pattern, why := range map[string]string{
		`(?=a)b`: "not translated", `a*+`: "possessive", "\\p{L}": "not supported alike", "kK": "printable ASCII", "": "not set or is empty",
	} {
		out, ds := run(t, s3Env, chain(pattern, false)...)
		is.Equal(len(out.Processors), 0) // all or nothing
		e := entry(ds, "predicates.p.pattern")
		if pattern == "" {
			e = entry(ds, "predicates.p.type")
		}
		is.Equal(got(e).status, kcmigrate.StatusUnsupported)
		if !strings.Contains(e.Reason, why) {
			t.Errorf("%q: reason %q does not mention %q", pattern, e.Reason, why)
		}
		is.Equal(got(entry(ds, "transforms.f.type")).blocking, true)
	}
}

// TestTopicUnknown: a class whose topic is undefined refuses every SMT that
// reads or writes it, with the reason the class gives, and still translates a
// Filter with no topic predicate.
func TestTopicUnknown(t *testing.T) {
	is := is.New(t)
	env := s3Env
	env.Topic, env.TopicUndefined = "", "The topic is not defined here for a reason of its own."
	out, ds := run(t, env, with("f,r",
		[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "p"},
		[]string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "a", "transforms.r.replacement", "b"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", "x"})...)
	is.Equal(len(out.Processors), 0)
	for _, key := range []string{"transforms.r.type", "predicates.p.type"} {
		e := entry(ds, key)
		is.Equal(got(e).code, "kc.smt_unsupported")
		is.True(strings.Contains(e.Reason, "for a reason of its own"))
	}
	out, _ = run(t, env, with("f", []string{"transforms.f.type", kc + "Filter"})...)
	is.Equal(len(out.Processors), 1)
}

// TestPredicate_TranslatedAtEachUsersPosition: one predicate named before
// and after a RegexRouter means two things, since TopicNameMatches reads the
// topic the router left; it is translated once per transform.
func TestPredicate_TranslatedAtEachUsersPosition(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, kafkaEnv, with("f1,r,f2",
		[]string{"transforms.f1.type", kc + "Filter", "transforms.f1.predicate", "p"},
		[]string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "orders-(\\d+)", "transforms.r.replacement", "o$1"},
		[]string{"transforms.f2.type", kc + "Filter", "transforms.f2.predicate", "p"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", `o\d+`})...)
	is.Equal(got(entry(ds, "predicates.p.pattern")), ok)
	is.Equal(len(out.Processors), 2)
	before, after := out.Processors[0].Condition, out.Processors[1].Condition
	is.True(before != after)
	rec := topicOf("orders-17")
	is.True(!conditionTrue(t, before, rec)) // the original topic: no match
	is.True(conditionTrue(t, after, rec))   // the routed topic o17 matches

	// A refusal met at one position is reported on the predicate whichever
	// user comes first, and refuses the chain.
	out, ds = run(t, kafkaEnv, with("f1,f2",
		[]string{"transforms.f1.type", kc + "Filter", "transforms.f1.predicate", "p"},
		[]string{"transforms.f2.type", kc + "Filter", "transforms.f2.predicate", "p"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "RecordIsTombstone"})...)
	is.Equal(len(out.Processors), 0)
	is.Equal(got(entry(ds, "predicates.p.type")).blocking, true)
}

// TestRegexRouter: the topic expression is Kafka Connect's matches() then
// replaceFirst(), a predicate folds into it, and everything the translation
// cannot keep exact is refused.
func TestRegexRouter(t *testing.T) {
	is := is.New(t)
	router := func(regex, repl string, extra ...string) []string {
		kvs := append([]string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", regex, "transforms.r.replacement", repl}, extra...)
		return with("r", kvs)
	}
	out, ds := run(t, kafkaEnv, router("(.*)\\.(.*)", "$2-$1")...)
	is.Equal(got(entry(ds, "transforms.r.regex")), ok)
	is.Equal(len(out.Processors), 0) // a router writes the topic setting, not a processor
	is.True(out.TopicChanged)
	is.Equal(eval(t, out.Topic, topicOf("inventory.orders")), "orders-inventory")
	is.Equal(eval(t, out.Topic, topicOf("payments")), "payments") // no full match: unchanged
	is.Equal(eval(t, out.Topic, topicOf("a.b.c")), "c-a.b")       // greedy: the first group takes a.b
	is.Equal(out.Transforms[0].Status, kcmigrate.StatusTranslated)

	// replaceFirst finds a proper prefix: a|ab on ab gives Xb.
	out, _ = run(t, kafkaEnv, router("a|ab", "X")...)
	is.Equal(eval(t, out.Topic, topicOf("ab")), "Xb")

	// A predicate on the router rewrites only the topics it matches.
	out, ds = run(t, kafkaEnv, with("r", []string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "(.*)", "transforms.r.replacement", "x-$1", "transforms.r.predicate", "p", "transforms.r.negate", "true"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", "audit.*"})...)
	is.Equal(got(entry(ds, "transforms.r.type")), ok)
	is.Equal(eval(t, out.Topic, topicOf("orders")), "x-orders")
	is.Equal(eval(t, out.Topic, topicOf("audit-1")), "audit-1")

	// A predicate that reads the topic after a router sees the routed one.
	out, _ = run(t, kafkaEnv, with("r,r2",
		[]string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "a", "transforms.r.replacement", "b"},
		[]string{"transforms.r2.type", kc + "RegexRouter", "transforms.r2.regex", "b", "transforms.r2.replacement", "c"})...)
	is.Equal(eval(t, out.Topic, topicOf("a")), "c")

	for name, tt := range map[string]struct {
		env  smt.Env
		kvs  []string
		code string
		why  string
	}{
		"missing regex":       {kafkaEnv, with("r", []string{"transforms.r.type", kc + "RegexRouter", "transforms.r.replacement", "x"}), "kc.smt_unsupported", "regex is not set"},
		"missing replacement": {kafkaEnv, with("r", []string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "x"}), "kc.smt_unsupported", "replacement is not set"},
		"lookahead":           {kafkaEnv, router("(?=a)b", "x"), "kc.smt_unsupported", "not translated"},
		"missing group":       {kafkaEnv, router("(a)", "$2"), "kc.smt_unsupported", "does not have"},
		"lone dollar":         {kafkaEnv, router("(a)", "x$"), "kc.smt_unsupported", "ends with $"},
		"backtick":            {kafkaEnv, router("(a)", "x`"), "kc.smt_unsupported", "backtick"},
		"key variant":         {kafkaEnv, with("r", []string{"transforms.r.type", kc + "RegexRouter$Key", "transforms.r.regex", "a", "transforms.r.replacement", "b"}), "kc.smt_unsupported", "has no class"},
		// The S3 destination has no topic setting; it names objects from
		// opencdc.collection only with a non-default partitioner.
		"s3 destination": {s3Env, router("a", "b"), "kc.target_capability_missing", "has no setting that names a Kafka topic"},
	} {
		t.Run(tt.why, func(t *testing.T) {
			out, ds := run(t, tt.env, tt.kvs...)
			is.Equal(len(out.Processors), 0)
			is.True(!out.TopicChanged)
			var found bool
			for _, d := range ds {
				if strings.HasPrefix(d.KV.Key, "transforms.r.") && d.Entry.Code == tt.code && strings.Contains(d.Entry.Reason, tt.why) {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: no entry with code %s mentioning %q", name, tt.code, tt.why)
			}
		})
	}
}

// TestRegexRouter_TopicOnPostgres: the router sees <prefix>.<schema>.<table>,
// and the chain starts with the topic guard.
func TestRegexRouter_TopicOnPostgres(t *testing.T) {
	is := is.New(t)
	out, _ := run(t, debeziumEnv, with("r", []string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", `dbz\.public\.(.*)`, "transforms.r.replacement", "cdc.$1"})...)
	is.Equal(len(out.Processors), 1) // only the topic guard
	is.Equal(out.Processors[0].ID, "smt-topic-guard")
	is.Equal(eval(t, out.Topic, topicOf("orders")), "cdc.orders")
	is.Equal(out.Transforms[0].Status, kcmigrate.StatusTranslated)
}

func TestHasHeaderKey(t *testing.T) {
	is := is.New(t)
	chain := func(name string) []string {
		return with("f",
			[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "h"},
			[]string{"predicates", "h", "predicates.h.type", kcp + "HasHeaderKey", "predicates.h.name", name})
	}
	out, ds := run(t, s3Env, chain(`x"trace`)...)
	is.Equal(got(entry(ds, "predicates.h.name")), ok)
	cond := out.Processors[0].Condition
	for _, tt := range []struct {
		md   opencdc.Metadata
		want bool
	}{
		{opencdc.Metadata{`kafka.header.x"trace`: ""}, true}, // a null or empty header is present
		{opencdc.Metadata{`kafka.header.x"trace`: "v", "other": "x"}, true},
		{opencdc.Metadata{"kafka.header.x": `"trace`}, false},
		{opencdc.Metadata{"a": `kafka.header.x"trace":`, "b": `"kafka.header.x\"trace":`}, false}, // a value that holds the needle
		{opencdc.Metadata{"kafka.header.X\"trace": ""}, false},                                    // header names are case sensitive
		{opencdc.Metadata{}, false},
		{opencdc.Metadata{`kafka.header.a"kafka.header.x"trace`: ""}, false}, // a key that only ends with the needle
	} {
		is.Equal(conditionTrue(t, cond, opencdc.Record{Metadata: tt.md}), tt.want) // metadata
	}

	mirror := s3Env
	mirror.SourceMirror = true
	for name, tt := range map[string]struct {
		env  smt.Env
		code string
	}{
		"source chain":     {debeziumEnv, "kc.smt_unsupported"},
		"mirror metadata":  {mirror, "kc.target_capability_missing"},
		"no header prefix": {func() smt.Env { e := s3Env; e.Source = "builtin:postgres"; return e }(), "kc.target_capability_missing"},
	} {
		out, ds := run(t, tt.env, chain("x")...)
		is.Equal(len(out.Processors), 0)
		if e := entry(ds, "predicates.h.type"); e.Status != kcmigrate.StatusUnsupported || e.Code != tt.code {
			t.Errorf("%s: %+v", name, e)
		}
	}
	_, ds = run(t, s3Env, chain("café")...)
	is.Equal(got(entry(ds, "predicates.h.name")), refused) // not printable ASCII: a name that is not valid UTF-8 cannot be told apart
	_, ds = run(t, s3Env, chain("")...)
	is.Equal(got(entry(ds, "predicates.h.type")).blocking, true)
}

// TestRecordIsTombstone_Refused: no oracle case shows what the predicate
// matches on a real Debezium envelope, and a Kafka source cannot tell a
// tombstone from an empty value, so it is refused everywhere, and a Filter
// on it with it.
func TestRecordIsTombstone_Refused(t *testing.T) {
	is := is.New(t)
	chain := with("f",
		[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "t"},
		[]string{"predicates", "t", "predicates.t.type", kcp + "RecordIsTombstone"})
	for name, tt := range map[string]struct {
		env  smt.Env
		code string
		why  string
	}{
		"debezium postgres": {debeziumEnv, "kc.smt_unsupported", "no oracle case"},
		"sink":              {s3Env, "kc.target_capability_missing", "null Kafka value and an empty one alike"},
	} {
		out, ds := run(t, tt.env, chain...)
		is.Equal(len(out.Processors), 0)
		e := entry(ds, "predicates.t.type")
		if e.Status != kcmigrate.StatusUnsupported || e.Code != tt.code || !strings.Contains(e.Reason, tt.why) || !e.Blocking {
			t.Errorf("%s: %+v", name, e)
		}
		is.Equal(got(entry(ds, "transforms.f.type")).blocking, true) // the Filter is refused with its predicate
	}
}

// TestTopicGuard: the guard is the first processor of a chain whose
// translators read the topic on a class that has one, and is absent
// otherwise; the SMTs' own entries point past it.
func TestTopicGuard(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, with("f,r",
		[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "p"},
		[]string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", "a", "transforms.r.replacement", "b"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", ".*"})...)
	is.Equal(len(out.Processors), 2)
	is.Equal(out.Processors[0].Plugin, "error")
	is.Equal(out.Processors[0].Settings["message"], "stray table")
	is.Equal(out.Processors[1].Plugin, "filter")
	is.Equal(entry(ds, "transforms.f.type").Target.ConfigPath, out.Processors[1].Path)
	is.Equal(entry(ds, "transforms").Target.ConfigPath, out.Processors[1].Path) // the first processor of an SMT, not the guard
	is.Equal(out.Transforms[0].Processor, "filter")

	// No topic read, no guard. A refused chain emits nothing at all.
	out, _ = run(t, debeziumEnv, with("f", []string{"transforms.f.type", kc + "Filter"})...)
	is.Equal(len(out.Processors), 1)
	out, _ = run(t, s3Env, with("f", []string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "p"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", "x"})...)
	is.Equal(len(out.Processors), 1) // an S3 sink has no guard
}

// TestCapabilities_KafkaHeaderPrefix pins the Kafka source's header
// metadata prefix, which HasHeaderKey's condition looks for, to the
// connector's own constant at the version compiled in: source.go writes
// metadata[MetadataKafkaHeaderPrefix+h.Key] = string(h.Value) outside mirror
// mode, the last value of a repeated name winning, a null value as "".
func TestCapabilities_KafkaHeaderPrefix(t *testing.T) {
	is := is.New(t)
	c := data(t).Capability("builtin:kafka", "source")
	is.Equal(c.HeaderPrefix, kafka.MetadataKafkaHeaderPrefix)
	is.Equal(data(t).Capability("builtin:postgres", "source").HeaderPrefix, "") // not claimed for any other plugin
	is.Equal(data(t).Capability("mysql", "source").HeaderPrefix, "")
}
