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

func TestFieldNamesInB5_HostileAreRefused(t *testing.T) {
	ident := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	chains := map[string]func(name string) []string{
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
	check := func(f fatalf, label, name string, kvs []string) {
		f.Helper()
		out, ds := run(t, debeziumEnv, kvs...)
		if len(out.Processors) == 0 {
			empty := strings.TrimFunc(name, func(r rune) bool { return r <= ' ' }) == ""
			if !refusedBlocking(ds) && !empty {
				f.Fatalf("%s %q: neither emitted nor refused", label, name)
			}
			return
		}
		if !ident.MatchString(strings.TrimSpace(strings.TrimRight(name, "?!"))) {
			f.Fatalf("%s %q is not an identifier and was translated", label, name)
		}
		checkProcessors(t, f, out)
	}
	for label, chain := range chains {
		check(t, label, "ok", chain("ok"))
		for _, h := range hostile {
			check(t, label, h, chain(h))
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringOf(rapid.SampledFrom([]rune("`\\\"{}$%\n a1_.:,-?!"))).Draw(rt, "name")
		for label, chain := range chains {
			check(rt, label, name, chain(name))
		}
	})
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
