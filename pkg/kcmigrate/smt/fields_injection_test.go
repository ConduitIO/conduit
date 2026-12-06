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
	"regexp"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"pgregory.net/rapid"
)

// The B5 translators write InsertField's static.value into a field.set value
// template, and field names into settings and conditions. Same bar as
// injection_test.go and reshape_injection_test.go.

func TestInsertField_HostileStaticValueIsInert(t *testing.T) {
	check := func(f fatalf, value string) {
		f.Helper()
		out, ds := run(t, debeziumEnv, afterUnwrap("i", insertClass, true, "transforms.i.static.field", "src", "transforms.i.static.value", value)...)
		if len(out.Processors) == 0 {
			if !refusedBlocking(ds) {
				f.Fatalf("value %q: neither emitted nor refused", value)
			}
			return
		}
		checkProcessors(t, f, out)
		_, byID := ids(out)
		set := byID["smt-i-2"].Settings["value"]
		shape, lits := shapeOf(f, set)
		if shape != "{(S)}" || len(lits) != 1 || lits[0] != strings.TrimSpace(value) {
			f.Fatalf("value %q: tree %s literals %q", value, shape, lits)
		}
		rec := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"id": 1}))
		if got := evalTemplate(f, set, rec); got != strings.TrimSpace(value) {
			f.Fatalf("value %q evaluates to %q", value, got)
		}
	}
	check(t, "plain")
	for _, h := range hostile {
		check(t, h)
		check(t, "x"+h+"y")
	}
	rapid.Check(t, func(rt *rapid.T) {
		check(rt, rapid.String().Draw(rt, "text"))
		check(rt, string(rapid.SliceOf(rapid.Byte()).Draw(rt, "bytes")))
		check(rt, rapid.StringOf(rapid.SampledFrom([]rune("`\\\"{}$%\n a1.*()"))).Draw(rt, "alphabet"))
	})
}

// b5FieldNameChains builds, per translator option, a chain that carries name.
// The insert chains take InsertField's optional "?" / "!" suffix; the others
// read the whole value as one field name.
var b5FieldNameChains = map[string]func(name string) []string{
	"insert static.field": func(n string) []string {
		return afterUnwrap("x", insertClass, true, "transforms.x.static.field", n, "transforms.x.static.value", "v")
	},
	"insert topic.field": func(n string) []string {
		return afterUnwrap("x", insertClass, true, "transforms.x.topic.field", n)
	},
	"hoist field": func(n string) []string {
		return afterUnwrap("x", hoistClass, false, "transforms.x.field", n)
	},
	"valuetokey fields": func(n string) []string {
		return afterUnwrap("x", toKeyClass, true, "transforms.x.fields", n)
	},
}

// kcFieldName is the field name Kafka Connect reads from a config value, for a
// label of b5FieldNameChains. Config strings are trimmed first (ConfigDef
// parses STRING as the trimmed value), and only then does InsertField drop one
// trailing "?" or "!" (InsertField.InsertionSpec.parse). Trimming after
// stripping is wrong: "_? " is the optional field "_", not the name "_? ".
// Checked against connect-transforms 4.2.0, the oracle's version (#3657).
func kcFieldName(label, raw string) string {
	name := strings.TrimSpace(raw)
	if strings.HasPrefix(label, "insert ") {
		if strings.HasSuffix(name, "?") || strings.HasSuffix(name, "!") {
			name = name[:len(name)-1]
		}
	}
	return name
}

// checkB5FieldName runs one chain and requires it to be refused, or translated
// only when Kafka Connect's field name is an identifier, and then to write
// exactly that field.
func checkB5FieldName(t *testing.T, f fatalf, label, name string, kvs []string) {
	f.Helper()
	ident := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	out, ds := run(t, debeziumEnv, kvs...)
	if len(out.Processors) == 0 {
		empty := kcFieldName(label, name) == ""
		if !refusedBlocking(ds) && !empty {
			f.Fatalf("%s %q: neither emitted nor refused", label, name)
		}
		return
	}
	want := kcFieldName(label, name)
	if !ident.MatchString(want) {
		f.Fatalf("%s %q (Kafka Connect field %q) is not an identifier and was translated", label, name, want)
	}
	checkProcessors(t, f, out)
	if strings.HasPrefix(label, "insert ") {
		for _, p := range out.Processors {
			if p.Plugin == "field.set" && !strings.HasSuffix(p.Settings["field"], "."+want) {
				f.Fatalf("%s %q writes %q, Kafka Connect inserts field %q", label, name, p.Settings["field"], want)
			}
		}
	}
}

func TestFieldNamesInB5_HostileAreRefused(t *testing.T) {
	for label, chain := range b5FieldNameChains {
		checkB5FieldName(t, t, label, "ok", chain("ok"))
		for _, h := range hostile {
			checkB5FieldName(t, t, label, h, chain(h))
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringOf(rapid.SampledFrom([]rune("`\\\"{}$%\n a1_.:,-?!"))).Draw(rt, "name")
		for label, chain := range b5FieldNameChains {
			checkB5FieldName(t, rt, label, name, chain(name))
		}
	})
}

// TestFieldNamesInB5_SuffixAndSpaceFollowKafkaConnect pins the inputs the
// property reached rarely (#3657): InsertField trims the config value, then
// reads a trailing "?" or "!" as the optional/required marker, so "_? " inserts
// the field "_" and is translated. The same text as a HoistField or ValueToKey
// name is one literal name, which is not an identifier and is refused.
func TestFieldNamesInB5_SuffixAndSpaceFollowKafkaConnect(t *testing.T) {
	translated := map[string]string{ // value -> field Kafka Connect inserts
		"_? ": "_", " _?": "_", "_?": "_", "x! ": "x", "x?": "x", "x!": "x",
	}
	for _, label := range []string{"insert static.field", "insert topic.field"} {
		for raw, want := range translated {
			checkB5FieldName(t, t, label, raw, b5FieldNameChains[label](raw))
			out, _ := run(t, debeziumEnv, b5FieldNameChains[label](raw)...)
			if len(out.Processors) == 0 {
				t.Fatalf("%s %q (Kafka Connect field %q) was refused, want translated", label, raw, want)
			}
		}
		for _, raw := range []string{"x?!", "x!?", "_??", "a b?", "?"} {
			out, ds := run(t, debeziumEnv, b5FieldNameChains[label](raw)...)
			if len(out.Processors) != 0 || !refusedBlocking(ds) {
				t.Fatalf("%s %q: want refused, got %d processors", label, raw, len(out.Processors))
			}
		}
	}
	for _, label := range []string{"hoist field", "valuetokey fields"} {
		for _, raw := range []string{"_?", "_? ", "x!"} {
			out, ds := run(t, debeziumEnv, b5FieldNameChains[label](raw)...)
			if len(out.Processors) != 0 || !refusedBlocking(ds) {
				t.Fatalf("%s %q: a suffix is part of the name here; want refused, got %d processors", label, raw, len(out.Processors))
			}
		}
	}
}

// TestB5_HostileAliasStaysText: the alias is in the error message of
// InsertField's and ValueToKey's fail processors.
func TestB5_HostileAliasStaysText(t *testing.T) {
	for _, a := range hostileAliases {
		for _, kvs := range [][]string{
			afterUnwrap(a, insertClass, true, "transforms."+a+".static.field", "src", "transforms."+a+".static.value", "v"),
			afterUnwrap(a, toKeyClass, true, "transforms."+a+".fields", "id"),
			afterUnwrap(a, hoistClass, false, "transforms."+a+".field", "f"),
		} {
			out, _ := run(t, debeziumEnv, kvs...)
			checkProcessors(t, t, out)
		}
	}
}
