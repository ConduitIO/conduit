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
	"text/template/parse"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"pgregory.net/rapid"
)

// A value of the Kafka Connect config becomes template source in the emitted
// pipeline. These tests parse everything the translators emit with the
// template engine the processors use (text/template with sprig, as
// pkg/processor and the builtin processors build it) and compare the PARSE
// TREE, not the text: a hostile value must leave the tree exactly the shape a
// benign value gives, with the value only in string literals.

// fatalf is what the checks need of a test, so a rapid property (whose *rapid.T
// is not a testing.TB) can use them and still shrink.
type fatalf interface {
	Helper()
	Fatalf(format string, args ...any)
}

// hostile is the corpus every value-taking translator is run on.
var hostile = []string{
	"`", "a`b", "`}}{{ .Payload }}{{`", "\"", "a\"b", "\"}}{{ .Key }}{{\"", `\`, `a\b`, `\"`, "\\`",
	"{{ .Payload }}", "{{", "}}", "}}{{", "{{{ .Payload }}}", "{{- .Payload -}}", "{{/* x */}}",
	"a\nb", "a\r\nb", "\x00", "a\x00b", "\t", "\x7f", "é", "\xff\xfe", "日本",
	"$", "$1", "${1}", "${HOME}", "$$", "$HOME", "x$", "$(id)",
	"%s", "%!v(x)", "'", "a'b",
}

// shapeOf parses tmpl as the processors do and returns the tree's shape with
// every string literal replaced by S, and the literals in order. A template
// with text outside an action, or a node kind the translators never emit, is a
// failure: it is the injection this file looks for.
func shapeOf(t fatalf, tmpl string) (string, []string) {
	t.Helper()
	tpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(tmpl)
	if err != nil {
		t.Fatalf("emitted template does not parse: %v\n%s", err, tmpl)
	}
	var lits []string
	var walk func(n parse.Node) string
	walk = func(n parse.Node) string {
		switch n := n.(type) {
		case *parse.ListNode:
			var parts []string
			for _, c := range n.Nodes {
				parts = append(parts, walk(c))
			}
			return strings.Join(parts, ";")
		case *parse.ActionNode:
			return "{" + walk(n.Pipe) + "}"
		case *parse.PipeNode:
			if len(n.Decl) > 0 {
				t.Fatalf("emitted template declares a variable: %s", tmpl)
			}
			var parts []string
			for _, c := range n.Cmds {
				parts = append(parts, walk(c))
			}
			return strings.Join(parts, "|")
		case *parse.CommandNode:
			var parts []string
			for _, a := range n.Args {
				parts = append(parts, walk(a))
			}
			return "(" + strings.Join(parts, " ") + ")"
		case *parse.StringNode:
			lits = append(lits, n.Text)
			return "S"
		case *parse.IdentifierNode, *parse.FieldNode, *parse.DotNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode, *parse.VariableNode:
			return n.String()
		default:
			t.Fatalf("emitted template has a %T (text or control flow the translators do not emit): %s", n, tmpl)
			return ""
		}
	}
	return walk(tpl.Tree.Root), lits
}

func evalTemplate(t fatalf, tmpl string, data any) string {
	t.Helper()
	tp, err := template.New("").Funcs(sprig.FuncMap()).Parse(tmpl)
	if err != nil {
		t.Fatalf("%v", err)
	}
	var b strings.Builder
	if err := tp.Execute(&b, data); err != nil {
		t.Fatalf("%s: %v", tmpl, err)
	}
	return b.String()
}

// checkLit asserts the one construct Lit promises for s.
func checkLit(t fatalf, s string) {
	t.Helper()
	lit := smt.Lit(s)
	shape, lits := shapeOf(t, "{{ "+lit+" }}")
	if shape != "{(S)}" || len(lits) != 1 || lits[0] != s {
		t.Fatalf("Lit(%q) = %s parses to %s %q, want one string literal of the value", s, lit, shape, lits)
	}
	if got := evalTemplate(t, "{{ "+lit+" }}", nil); got != s {
		t.Fatalf("Lit(%q) evaluates to %q", s, got)
	}
	// The literal travels through the engine's ${VAR} resolver in a setting;
	// it must come out unchanged and without asking for a variable.
	for _, c := range []string{"$", "`", "{", "}"} {
		if strings.Contains(lit, c) {
			t.Fatalf("Lit(%q) = %s holds %q", s, lit, c)
		}
	}
	out, err := env.ResolveSettings(nil, map[string]string{"x": "{{ " + lit + " }}"})
	if err != nil || out["x"] != "{{ "+lit+" }}" {
		t.Fatalf("Lit(%q) = %s is changed by the settings resolver: %v %v", s, lit, out, err)
	}
}

func TestLit_HostileValues(t *testing.T) {
	for _, s := range hostile {
		t.Run("", func(t *testing.T) { checkLit(t, s) })
	}
}

// TestLit_Property: for every string, bytes that are not UTF-8 included, the
// literal is one string token that evaluates to the string.
func TestLit_Property(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		checkLit(rt, string(rapid.SliceOf(rapid.Byte()).Draw(rt, "bytes")))
		checkLit(rt, rapid.String().Draw(rt, "string"))
		checkLit(rt, rapid.StringOf(rapid.SampledFrom([]rune("`\"\\{}$%\n a1.*()"))).Draw(rt, "alphabet"))
	})
}

func TestFieldPresent_HostileNames(t *testing.T) {
	benign, _ := shapeOf(t, "{{ "+smt.FieldPresent(smt.SideValue, "id")+" }}")
	for _, name := range hostile {
		shape, lits := shapeOf(t, "{{ "+smt.FieldPresent(smt.SideValue, name)+" }}")
		if shape != benign || lits[len(lits)-1] != name {
			t.Errorf("FieldPresent(%q): shape %s, literals %q", name, shape, lits)
		}
	}
}

// TestTemplateText: the text of a setting the processor parses as a template
// (the error processor's message) parses to text and no action, whatever it
// quotes of the config.
func TestTemplateText(t *testing.T) {
	check := func(t fatalf, s string) {
		t.Helper()
		got := smt.TemplateText(s)
		// What the processor receives is what the engine's resolver leaves.
		res, err := env.ResolveSettings(nil, map[string]string{"m": got})
		if err != nil {
			t.Fatalf("TemplateText(%q) = %q is refused by the settings resolver: %v", s, got, err)
		}
		tpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(res["m"])
		if err != nil {
			t.Fatalf("TemplateText(%q) = %q does not parse: %v", s, got, err)
		}
		for _, n := range tpl.Tree.Root.Nodes {
			if _, ok := n.(*parse.TextNode); !ok {
				t.Fatalf("TemplateText(%q) = %q has a %T", s, got, n)
			}
		}
	}
	for _, s := range hostile {
		check(t, s)
	}
	rapid.Check(t, func(rt *rapid.T) {
		check(rt, rapid.StringOf(rapid.SampledFrom([]rune("{}$ .xP-\n"))).Draw(rt, "text"))
	})
	// The error processor's message of FailRecord is that text.
	p := smt.FailRecord("true", "alias {{{ .Payload }}} $x")
	check(t, p.Settings["message"]) // already escaped once: still no action
}

func routerChain(regex, repl string) []string {
	return with("r", []string{"transforms.r.type", kc + "RegexRouter", "transforms.r.regex", regex, "transforms.r.replacement", repl})
}

func patternChain(pattern string) []string {
	return with("f",
		[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "p"},
		[]string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", pattern})
}

func headerChain(name string) []string {
	return with("f",
		[]string{"transforms.f.type", kc + "Filter", "transforms.f.predicate", "h"},
		[]string{"predicates", "h", "predicates.h.type", kcp + "HasHeaderKey", "predicates.h.name", name})
}

// settingUnchanged asserts the engine's ${VAR} resolver leaves the emitted
// setting as it is: it neither expands nor rejects it.
func settingUnchanged(t fatalf, setting string) {
	t.Helper()
	out, err := env.ResolveSettings(nil, map[string]string{"s": setting})
	if err != nil || out["s"] != setting {
		t.Fatalf("the settings resolver changes the emitted setting %q: %q %v", setting, out["s"], err)
	}
}

// refusedBlocking reports whether ds holds a blocking entry.
func refusedBlocking(ds []rules.Decision) bool {
	for _, d := range ds {
		if d.Entry.Blocking {
			return true
		}
	}
	return false
}

// checkRouter runs RegexRouter on the values: refused (true), or a topic
// expression with the benign tree and the values only in its literals. t runs
// the translator, f reports.
func checkRouter(t *testing.T, f fatalf, benign, regex, repl string) (refused bool) {
	f.Helper()
	out, ds := run(t, kafkaEnv, routerChain(regex, repl)...)
	if !out.TopicChanged {
		if len(out.Processors) != 0 || !refusedBlocking(ds) {
			f.Fatalf("router %q %q: neither emitted nor refused", regex, repl)
		}
		return true
	}
	shape, lits := shapeOf(f, out.Topic)
	pat := strings.TrimSpace(regex)
	if shape != benign || len(lits) != 6 || lits[0] != "^(?:"+pat+")" || lits[4] != "^(?:"+pat+")$" {
		f.Fatalf("router %q %q: tree %s literals %q\n%s", regex, repl, shape, lits, out.Topic)
	}
	if strings.Contains(out.Topic, "`") {
		f.Fatalf("router %q %q: a backtick in %s", regex, repl, out.Topic)
	}
	settingUnchanged(f, out.Topic)
	evalTemplate(f, out.Topic, topicOf("abc")) // runs: no execution error from a mangled literal
	return false
}

func benignRouterShape(t *testing.T) string {
	t.Helper()
	out, _ := run(t, kafkaEnv, routerChain("(a)", "x-$1")...)
	shape, _ := shapeOf(t, out.Topic)
	return shape
}

func TestRegexRouter_HostileValuesAreInert(t *testing.T) {
	benign := benignRouterShape(t)
	if checkRouter(t, t, benign, "(a)", "x-$1") {
		t.Fatal("the benign router is refused")
	}
	var refused int
	for _, h := range hostile {
		for _, r := range [][2]string{{h, "x"}, {"(a)", h}, {"(" + h + ")", "$1"}, {h, h}} {
			if checkRouter(t, t, benign, r[0], r[1]) {
				refused++
			}
		}
	}
	t.Logf("%d of %d hostile router configs refused, the rest rendered inert", refused, 4*len(hostile))
}

func TestRegexRouter_HostileProperty(t *testing.T) {
	benign := benignRouterShape(t)
	alphabet := []rune("`\\\"{}$%\n a1.*()[]|^?<>x-_\t")
	rapid.Check(t, func(rt *rapid.T) {
		regex := rapid.StringOf(rapid.SampledFrom(alphabet)).Draw(rt, "regex")
		repl := rapid.StringOf(rapid.SampledFrom(alphabet)).Draw(rt, "replacement")
		checkRouter(t, rt, benign, regex, repl)
	})
}

func TestTopicNameMatches_HostilePatternsAreInert(t *testing.T) {
	check := func(f fatalf, benign, pattern string) {
		f.Helper()
		out, ds := run(t, s3Env, patternChain(pattern)...)
		if len(out.Processors) == 0 {
			if !refusedBlocking(ds) {
				f.Fatalf("pattern %q: neither emitted nor refused", pattern)
			}
			return
		}
		shape, lits := shapeOf(f, out.Processors[0].Condition)
		if shape != benign || len(lits) != 2 || lits[0] != "^(?:"+strings.TrimSpace(pattern)+")$" {
			f.Fatalf("pattern %q: tree %s literals %q", pattern, shape, lits)
		}
		settingUnchanged(f, out.Processors[0].Condition)
		evalTemplate(f, out.Processors[0].Condition, topicOf("abc"))
	}
	o, _ := run(t, s3Env, patternChain("a.*")...)
	benign, _ := shapeOf(t, o.Processors[0].Condition)
	for _, h := range hostile {
		check(t, benign, h)
		check(t, benign, "("+h+")")
	}
	rapid.Check(t, func(rt *rapid.T) {
		check(rt, benign, rapid.StringOf(rapid.SampledFrom([]rune("`\\\"{}$\n a.*()x"))).Draw(rt, "pattern"))
	})
}

func TestHasHeaderKey_HostileNamesAreInert(t *testing.T) {
	check := func(f fatalf, benign, name string) {
		f.Helper()
		out, ds := run(t, s3Env, headerChain(name)...)
		if len(out.Processors) == 0 {
			if !refusedBlocking(ds) {
				f.Fatalf("name %q: neither emitted nor refused", name)
			}
			return
		}
		shape, lits := shapeOf(f, out.Processors[0].Condition)
		want := "kafka.header." + strings.TrimSpace(name)
		if shape != benign || len(lits) != 6 || lits[1] != want || lits[4] != want {
			f.Fatalf("name %q: tree %s literals %q", name, shape, lits)
		}
		settingUnchanged(f, out.Processors[0].Condition)
		evalTemplate(f, out.Processors[0].Condition, opencdc.Record{Metadata: opencdc.Metadata{want: "v"}})
	}
	o, _ := run(t, s3Env, headerChain("x-trace")...)
	benign, _ := shapeOf(t, o.Processors[0].Condition)
	for _, h := range hostile {
		check(t, benign, h)
	}
	rapid.Check(t, func(rt *rapid.T) {
		check(rt, benign, rapid.StringOf(rapid.SampledFrom([]rune("`\\\"{}$\n a.x"))).Draw(rt, "name"))
	})
}

// TestFailRecordMessage_StaysText: a transform alias reaches the message of
// the error processor; it must stay text.
func TestFailRecordMessage_StaysText(t *testing.T) {
	for _, h := range hostile {
		msg := smt.FailRecord("true", "transform "+h+" rejected the record").Settings["message"]
		tpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(env.CollapseEscapes(msg))
		if err != nil {
			t.Errorf("%q: %v", h, err)
			continue
		}
		for _, n := range tpl.Tree.Root.Nodes {
			if _, ok := n.(*parse.TextNode); !ok {
				t.Errorf("%q: message has a %T", h, n)
			}
		}
	}
}
