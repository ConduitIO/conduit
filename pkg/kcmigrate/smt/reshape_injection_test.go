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
	"text/template"
	"text/template/parse"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"pgregory.net/rapid"
)

// The B4b translators write field names into processor settings (field.exclude
// fields, field.rename mapping) and into conditions (FieldPresentAt), and the
// alias into an error message. Field names are allow-listed to identifiers; a
// name outside the list is refused. These tests hold that to the same bar as
// the B4a values (injection_test.go): whatever is accepted leaves the emitted
// tree and settings exactly as a benign value does.

var (
	plainSetting = regexp.MustCompile(`^[A-Za-z0-9_.,:]*$`)
	plainID      = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// hostileAliases are transform aliases (they end in the processor ID and in
// the message of the error processor).
var hostileAliases = []string{"a`b", "a{{.Payload}}b", `a"b`, "a$b", "a}}{{b", "{{{x", "a${HOME}", "a%sb", "a b", "é"}

// checkProcessors asserts what every processor a translator emitted must hold,
// whatever the config said: settings are plain paths (or, for the error
// processor, message text that parses as text only), conditions parse to
// the expected shapes with literals only, the ID is plain.
func checkProcessors(t *testing.T, f fatalf, out smt.Outcome, nameLits ...string) {
	f.Helper()
	for _, p := range out.Processors {
		if !plainID.MatchString(p.ID) {
			f.Fatalf("processor ID %q is not plain", p.ID)
		}
		for k, v := range p.Settings {
			switch {
			case p.Plugin == "error" && k == "message":
				res, err := env.ResolveSettings(nil, map[string]string{k: v})
				if err != nil {
					f.Fatalf("error message %q is refused by the settings resolver: %v", v, err)
				}
				tpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(res[k])
				if err != nil {
					f.Fatalf("error message %q does not parse: %v", v, err)
				}
				for _, n := range tpl.Tree.Root.Nodes {
					if _, ok := n.(*parse.TextNode); !ok {
						f.Fatalf("error message %q has a %T", v, n)
					}
				}
			case p.Plugin == "error" && k == "code":
			case p.Plugin == "field.set" && k == "value": // a template: one expression, literals only
				shapeOf(f, v)
				settingUnchanged(f, v)
			case p.Plugin == "field.set" && k == "type":
			case strings.HasPrefix(p.ID, "smt-schema-"): // the chain's own static metadata keys
			default:
				if !plainSetting.MatchString(v) {
					f.Fatalf("%s %s = %q is not a plain path", p.Plugin, k, v)
				}
			}
		}
		if p.Condition != "" {
			shapeOf(f, p.Condition) // parses, and holds no text or control flow
			settingUnchanged(f, p.Condition)
		}
	}
	_ = t
}

func exclusionChain(alias string, names ...string) []string {
	return chainWith("u,"+alias, unwrapKVs(),
		replaceKVs(alias, "transforms."+alias+".exclude", strings.Join(names, ",")))
}

// listed returns the names an exclude option holds once its comma separator is
// applied: exclusionChain joins its names with a comma, so a name that holds
// one is several names, each of which must be an identifier (#3634). A rename
// has no list and is checked as drawn.
func listed(name string) []string { return strings.Split(name, ",") }

func renameChain(alias, from, to string) []string {
	return chainWith("u,"+alias, unwrapKVs(),
		replaceKVs(alias, "transforms."+alias+".renames", from+":"+to))
}

func TestReplaceField_HostileValuesAreInert(t *testing.T) {
	ident := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	check := func(f fatalf, kvs []string, names ...string) (refused bool) {
		f.Helper()
		out, ds := run(t, debeziumEnv, kvs...)
		if len(out.Processors) == 0 {
			// Java's trim drops every character up to a space, so such a name
			// is no name: Kafka Connect excludes nothing, and so does the chain.
			empty := true
			for _, n := range names {
				empty = empty && strings.TrimFunc(n, func(r rune) bool { return r <= ' ' }) == ""
			}
			if !refusedBlocking(ds) && !empty {
				f.Fatalf("%q: neither emitted nor refused", names)
			}
			return true
		}
		for _, n := range names {
			if !ident.MatchString(strings.TrimSpace(n)) {
				f.Fatalf("%q is not an identifier and was translated", n)
			}
		}
		checkProcessors(t, f, out)
		return false
	}
	if check(t, exclusionChain("x", "ssn", "card"), "ssn", "card") {
		t.Fatal("benign exclude refused")
	}
	if check(t, renameChain("y", "note", "remark"), "note", "remark") {
		t.Fatal("benign rename refused")
	}
	// The draw rapid found (#3634): a comma inside a name is a list separator.
	check(t, exclusionChain("x", "x,x"), listed("x,x")...)
	for _, h := range hostile {
		check(t, exclusionChain("x", h), listed(h)...)
		check(t, exclusionChain("x", "ok", h), listed(h)...)
		check(t, renameChain("y", h, "to"), h)
		check(t, renameChain("y", "from", h), h)
	}
	for _, a := range hostileAliases {
		// The alias reaches the ID, the error message of a rename and the
		// report; a hostile alias is accepted or refused, never code.
		check(t, renameChain(a, "note", "remark"), "note", "remark")
		check(t, exclusionChain(a, "ssn"), "ssn")
	}
	rapid.Check(t, func(rt *rapid.T) {
		alphabet := []rune("`\\\"{}$%\n a1_.:,-xÿ")
		name := rapid.StringOf(rapid.SampledFrom(alphabet)).Draw(rt, "name")
		to := rapid.StringOf(rapid.SampledFrom(alphabet)).Draw(rt, "to")
		check(rt, exclusionChain("x", name), listed(name)...)
		check(rt, renameChain("y", name, to), name, to)
	})
}

// TestExtractFields_HostileValues: ExtractField's field and ExtractNewRecordState's
// options are compared with fixed words; a hostile value is refused and
// writes nothing.
func TestExtractFields_HostileValues(t *testing.T) {
	for _, h := range hostile {
		out, ds := run(t, debeziumEnv, chainWith("e", []string{"transforms.e.type", extract, "transforms.e.field", h, "transforms.e.replace.null.with.default", "false"})...)
		if h != "after" && (len(out.Processors) != 0 || !refusedBlocking(ds)) {
			t.Errorf("ExtractField field %q: processors %d, blocking %v", h, len(out.Processors), refusedBlocking(ds))
		}
		out, ds = run(t, debeziumEnv, chainWith("u", append(unwrapKVs(), "transforms.u.delete.tombstone.handling.mode", h))...)
		if len(out.Processors) != 0 || !refusedBlocking(ds) {
			t.Errorf("delete.tombstone.handling.mode %q: processors %d, blocking %v", h, len(out.Processors), refusedBlocking(ds))
		}
		checkProcessors(t, t, out)
	}
}

// TestExtractNewRecordState_ValueIsNotQuoted: the reason for an option value
// that is not translated quotes a short plain word, and nothing else, because
// the report goes to a terminal and to Markdown.
func TestExtractNewRecordState_ValueIsNotQuoted(t *testing.T) {
	check := func(f fatalf, value string) {
		f.Helper()
		_, ds := run(t, debeziumEnv, chainWith("u", append(unwrapKVs(), "transforms.u.delete.tombstone.handling.mode", value))...)
		e := entry(ds, "transforms.u.delete.tombstone.handling.mode")
		if !e.Blocking {
			f.Fatalf("%q: not refused", value)
		}
		for _, r := range e.Reason {
			if r < 0x20 || r == 0x7f {
				f.Fatalf("%q: the reason holds a control character: %q", value, e.Reason)
			}
		}
		if strings.TrimSpace(value) != "" && !plainWord.MatchString(strings.TrimSpace(value)) && strings.Contains(e.Reason, strings.TrimSpace(value)) {
			f.Fatalf("%q: the reason quotes the value: %q", value, e.Reason)
		}
	}
	check(t, "rewrite")
	for _, h := range hostile {
		check(t, "x"+h)
	}
	check(t, "x\x1b[31mRED|\n## injected\n[click](http://evil)")
	rapid.Check(t, func(rt *rapid.T) {
		check(rt, "x"+rapid.String().Draw(rt, "value"))
	})
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
