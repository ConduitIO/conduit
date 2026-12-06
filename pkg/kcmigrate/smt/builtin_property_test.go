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
	"flag"
	"fmt"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"pgregory.net/rapid"
)

// realChain draws a chain of the shipped classes (translated, refused and
// unknown ones), with predicates, negate and options, as key/value pairs.
//
// Most classes are refused on the test environments, so a chain made of
// arbitrary links translates in about 4% of draws and a sample of 100 holds
// none about once in 60 runs (#3634). Half of the chains are therefore drawn
// from the two classes the environments translate and carry no predicate, so
// the translated side of the properties is exercised in every sample.
func realChain(t *rapid.T) []kv {
	classes := []string{
		kc + "Filter", kc + "RegexRouter", kc + "ReplaceField$Value", kc + "RegexRouter$Key", "com.example.Custom",
		enrsClass, kc + "ExtractField$Value", kc + "Flatten$Value",
	}
	translatable := rapid.Bool().Draw(t, "translatable")
	if translatable {
		classes = []string{kc + "Filter", kc + "RegexRouter"}
	}
	preds := []string{kcp + "TopicNameMatches", kcp + "HasHeaderKey", kcp + "RecordIsTombstone", "com.example.CustomPredicate"}
	patterns := []string{"orders.*", "a|ab", "(?=x)", "CANARY-pattern", `dbz\.public\.(.*)`}
	replacements := []string{"x-$1", "y", "$2", "z$"}
	if translatable {
		patterns, replacements = []string{"orders.*", "a|ab", `dbz\.public\.(.*)`}, []string{"x-$1", "y"}
	}
	n := rapid.IntRange(1, 4).Draw(t, "links")
	aliases := []string{"a", "b", "c", "d"}[:n]
	out := []kv{{"transforms", strings.Join(aliases, ",")}}
	if !translatable {
		out = append(out, kv{"predicates", "p,q"})
	}
	for i, al := range aliases {
		class := rapid.SampledFrom(classes).Draw(t, "class")
		out = append(out, kv{"transforms." + al + ".type", class})
		switch {
		case strings.Contains(class, "RegexRouter"):
			out = append(out, kv{"transforms." + al + ".regex", rapid.SampledFrom(patterns).Draw(t, "regex")}, kv{"transforms." + al + ".replacement", rapid.SampledFrom(replacements).Draw(t, "replacement")})
		case strings.Contains(class, "ReplaceField"):
			out = append(out, kv{"transforms." + al + ".exclude", rapid.SampledFrom([]string{"CANARY-field", "CANARY_ok"}).Draw(t, "exclude")})
			if rapid.Bool().Draw(t, "rename") {
				out = append(out, kv{"transforms." + al + ".renames", rapid.SampledFrom([]string{"CANARY_a:CANARY_b", "CANARY_a:CANARY_b,CANARY_b:CANARY_a", "CANARY-a:b"}).Draw(t, "renames")})
			}
			if rapid.Bool().Draw(t, "nulls") {
				out = append(out, kv{"transforms." + al + ".replace.null.with.default", "false"})
			}
		case class == enrsClass:
			if rapid.Bool().Draw(t, "nulls") {
				out = append(out, kv{"transforms." + al + ".replace.null.with.default", "false"})
			}
			if rapid.Bool().Draw(t, "option") {
				out = append(out, kv{"transforms." + al + ".add.fields", "CANARY_field"})
			}
		case strings.Contains(class, "ExtractField"):
			out = append(out, kv{"transforms." + al + ".field", rapid.SampledFrom([]string{"after", "CANARY_field"}).Draw(t, "field")})
			if rapid.Bool().Draw(t, "nulls") {
				out = append(out, kv{"transforms." + al + ".replace.null.with.default", "false"})
			}
		}
		if !translatable && rapid.IntRange(0, 2).Draw(t, "pred") == 0 {
			out = append(out, kv{"transforms." + al + ".predicate", rapid.SampledFrom([]string{"p", "q"}).Draw(t, "which")})
			if rapid.Bool().Draw(t, "negate") {
				out = append(out, kv{"transforms." + al + ".negate", "true"})
			}
		}
		_ = i
	}
	if translatable {
		return out
	}
	out = append(out,
		kv{"predicates.p.type", rapid.SampledFrom(preds).Draw(t, "ptype")}, kv{"predicates.p.pattern", rapid.SampledFrom(patterns).Draw(t, "ppattern")},
		kv{"predicates.q.type", rapid.SampledFrom(preds).Draw(t, "qtype")}, kv{"predicates.q.name", "x-trace"})
	return out
}

// TestBuiltin_ChainProperties holds the chain properties of the design for
// the translators Builtin ships, over generated chains on the Debezium
// Postgres and S3 sink environments:
//   - completeness: Apply decides every claimed key and every entry meets the
//     report contract; no value reaches the report;
//   - all or nothing: a blocking key means no processor of the chain, and no
//     topic change;
//   - determinism: the same outcomes, processors and topic for a reversed key
//     order;
//   - the topic guard is the first processor exactly when a translated chain
//     reads the topic on a class that has a guard.
func TestBuiltin_ChainProperties(t *testing.T) { //nolint:gocyclo // one property check per guarantee, read in the order the doc states them
	var translated, refusedChains int
	rapid.Check(t, func(rt *rapid.T) {
		env := rapid.SampledFrom([]smt.Env{debeziumEnv, s3Env}).Draw(rt, "env")
		kvs := realChain(rt)
		ds := decisions(t, flat(kvs)...)
		out, err := smt.Apply(data(t), smt.Builtin(), env, ds)
		if err != nil {
			rt.Fatalf("%v\n%v", err, kvs)
		}
		rep := kcmigrate.NewReport("test")
		rep.Connectors = append(rep.Connectors, kcmigrate.ReportConnector{Name: "c", Class: pgClass, Role: kcmigrate.RoleSource, Entries: rules.Entries(ds), Notes: []kcmigrate.Note{}, Transforms: out.Transforms})
		rep.Summarize()
		if err := rep.Validate(); err != nil {
			t.Fatal(err)
		}
		b, err := kcmigrate.MarshalReport(rep)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "CANARY") {
			rt.Fatalf("a value reached the report\n%v", kvs)
		}
		blocked := false
		for _, d := range ds {
			if d.Entry.Blocking {
				blocked = true
			}
		}
		if blocked && (len(out.Processors) > 0 || out.TopicChanged) {
			rt.Fatalf("a key blocks but the chain wrote %d processors (topic changed: %v)\n%v", len(out.Processors), out.TopicChanged, kvs)
		}
		if blocked {
			refusedChains++
		} else {
			translated++
			if env.TopicGuard != "" && len(out.Processors) > 0 {
				readsTopic := out.TopicChanged
				for _, p := range out.Processors {
					readsTopic = readsTopic || strings.Contains(p.Condition, "opencdc.collection")
				}
				if first := out.Processors[0].ID == "smt-topic-guard"; first != readsTopic {
					rt.Fatalf("guard first: %v, chain reads the topic: %v\n%v", first, readsTopic, kvs)
				}
			}
		}

		rev := make([]kv, len(kvs))
		for i := range kvs {
			rev[len(kvs)-1-i] = kvs[i]
		}
		rds := decisions(t, flat(rev)...)
		rout, err := smt.Apply(data(t), smt.Builtin(), env, rds)
		if err != nil {
			rt.Fatalf("reversed: %v", err)
		}
		if fmt.Sprint(outcomes(rds)) != fmt.Sprint(outcomes(ds)) || fmt.Sprint(rout) != fmt.Sprint(out) {
			rt.Fatalf("the outcome depends on key order\n%v", kvs)
		}
	})
	if translated == 0 || refusedChains == 0 {
		t.Fatalf("the generator reached %d translated and %d refused chains", translated, refusedChains)
	}
}

// TestBuiltin_ChainProperties_Seed253 pins the seed on which the
// generator drew 100 chains and none translated (#3634): the property must
// pass on it, translated side included. rapid takes its seed from a flag, so
// the test sets it for the one run and restores it.
func TestBuiltin_ChainProperties_Seed253(t *testing.T) {
	f := flag.Lookup("rapid.seed")
	if f == nil {
		t.Skip("rapid.seed flag not registered")
	}
	old := f.Value.String()
	if err := flag.Set("rapid.seed", "253"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = flag.Set("rapid.seed", old) })
	TestBuiltin_ChainProperties(t)
}
