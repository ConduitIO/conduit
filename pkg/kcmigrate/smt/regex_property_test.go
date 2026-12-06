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

package smt

import (
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"pgregory.net/rapid"
)

// patternAtoms are pieces of java.util.regex patterns over Kafka topic names,
// most of them translatable and some not, so the property sees both outcomes.
var patternAtoms = []string{
	"a", "b", "ab", "x", "1", "-", "_", `\.`, ".", ".*", ".+?", ".*?", "[a-c]", "[^.]", `\d+`, `\w*`,
	"(a|ab)", "(x)?", "(.*)", `(\w+)`, "(?:a|b)", "(?<name>[a-b]+)", "(?i)A", "^", "$", `\b`,
	"(?=a)", `\1`, "a*+", `[[:alpha:]]`, `\p{L}`, "(a*)*",
}

// replacementAtoms are pieces of a Java replacement string.
var replacementAtoms = []string{"X", "-", "_", ".", "$0", "$1", "$2", "$12", "${name}", "${1}", `\$`, `\\`, "$", `\`, "${", "$x"}

// TestRegexRoute_Property: for every pattern, replacement and topic of the
// generated space that the translators accept, the topic expression written
// into the pipeline (a sprig template, evaluated as the Kafka destination
// does) gives what an independent reading of Kafka Connect's RegexRouter
// gives: the topic itself when the pattern does not match all of it, else
// replaceFirst, read with javaReplacement. And nothing accepted fails to
// parse or panics in the template engine.
func TestRegexRoute_Property(t *testing.T) {
	funcs := sprig.FuncMap()
	var accepted, refused int
	rapid.Check(t, func(t *rapid.T) {
		pattern := strings.Join(rapid.SliceOfN(rapid.SampledFrom(patternAtoms), 1, 4).Draw(t, "pattern"), "")
		repl := strings.Join(rapid.SliceOfN(rapid.SampledFrom(replacementAtoms), 0, 4).Draw(t, "replacement"), "")
		topic := rapid.StringOfN(rapid.SampledFrom([]rune("abx1-_.AB")), 0, 8, -1).Draw(t, "topic")

		re, why := translatePattern(pattern)
		if why != "" {
			refused++
			return
		}
		rep, why := translateReplacement(repl, re)
		if why != "" {
			refused++
			return
		}
		accepted++

		tmpl, err := template.New("topic").Funcs(funcs).Parse("{{ " + RegexRoute(re.pattern, rep, ".T") + " }}")
		if err != nil {
			t.Fatalf("%q: the expression does not parse: %v", pattern, err)
		}
		var b strings.Builder
		if err := tmpl.Execute(&b, map[string]string{"T": topic}); err != nil {
			t.Fatalf("%q on %q: %v", pattern, topic, err)
		}

		want := topic
		if regexp.MustCompile(`^(?:` + re.pattern + `)$`).MatchString(topic) {
			m := regexp.MustCompile(`^(?:` + re.pattern + `)`).FindStringSubmatchIndex(topic)
			groups, ok := make([]string, len(m)/2), make([]bool, len(m)/2)
			for i := range groups {
				if m[2*i] >= 0 {
					groups[i], ok[i] = topic[m[2*i]:m[2*i+1]], true
				}
			}
			got, jerr := javaReplacement(repl, groups, ok, re.names)
			if jerr != nil {
				t.Fatalf("%q with %q: translated, but Java rejects the replacement", pattern, repl)
			}
			want = got + topic[m[1]:]
		}
		if b.String() != want {
			t.Fatalf("pattern %q replacement %q on %q: expression gives %q, Kafka Connect gives %q", pattern, repl, topic, b.String(), want)
		}
	})
	if accepted == 0 || refused == 0 {
		t.Fatalf("the generator reached %d accepted and %d refused combinations", accepted, refused)
	}
}

// TestTranslatePattern_NeverGuesses: a pattern accepted by the translator
// is printable ASCII and RE2-compilable, whatever the generated atoms are,
// and the translator is deterministic.
func TestTranslatePattern_NeverGuesses(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pattern := strings.Join(rapid.SliceOfN(rapid.SampledFrom(append(patternAtoms, "K", "`", "\t", "é")), 1, 5).Draw(t, "pattern"), "")
		re, why := translatePattern(pattern)
		again, why2 := translatePattern(pattern)
		if why != why2 || re.pattern != again.pattern {
			t.Fatalf("%q: not deterministic", pattern)
		}
		if why != "" {
			return
		}
		if !isPrintableASCII(pattern) || strings.Contains(pattern, "`") {
			t.Fatalf("%q accepted with a character outside printable ASCII or a backtick", pattern)
		}
		if _, err := regexp.Compile(`^(?:` + re.pattern + `)$`); err != nil {
			t.Fatalf("%q accepted but does not compile: %v", pattern, err)
		}
	})
}
