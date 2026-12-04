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

package emit

import (
	"maps"
	"slices"
	"strings"
)

// Value is the text of a setting as the pipeline file holds it.
//
// Conduit expands ${NAME} and $NAME in every connector and processor setting
// when the pipeline starts (env.ResolveEnv, called by the engine's settings
// resolver and by runnable processors) and reads "$$" as a literal "$"
// (pkg/foundation/env/env.go). A setting mixes two kinds of text: literal text
// from the Kafka Connect config, in which every "$" must be written "$$", and
// the ${VAR} references migrate writes for secrets and required settings,
// which must stay references.
//
// Value keeps them apart by construction. Literal escapes every "$", Ref
// writes a reference, and nothing else in this package turns a string into a
// Value (Join, Concat and withPlaceholders combine Values or escape their
// input first). Whether a ${NAME} resolves therefore depends on which
// constructor built it, never on what its text spells: a Kafka Connect
// literal ${ES_PASSWORD} next to a password migrate wrote as ${ES_PASSWORD}
// stays a literal (invariant 6: a value is never silently changed, here into
// a secret). The zero Value is the empty setting.
type Value struct{ text string }

// Literal is s as literal text: Conduit resolves the result back to s.
func Literal(s string) Value { return Value{text: strings.ReplaceAll(s, "$", "$$")} }

// Ref is a reference to the environment variable env, which Conduit replaces
// with the variable's value at pipeline start. Only migrate's own variables
// (Plan.secrets, the required-settings variables) are built with it; a value
// from the Kafka Connect config never is.
func Ref(env string) Value { return Value{text: "${" + env + "}"} }

// Concat is the Values one after another.
func Concat(vs ...Value) Value {
	var b strings.Builder
	for _, v := range vs {
		b.WriteString(v.text)
	}
	return Value{text: b.String()}
}

// Join is the Values separated by the literal sep.
func Join(vs []Value, sep string) Value {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = v.text
	}
	return Value{text: strings.Join(parts, Literal(sep).text)}
}

// String is the file text: escaped literals and references.
func (v Value) String() string { return v.text }

// withPlaceholders is s as literal text in which each placeholder is replaced
// by its Value. It is for strings a library composed (net/url, the mysql
// Config) around placeholder tokens. The placeholders contain no "$", so
// escaping s leaves them intact, and the kinds refuse any input value that
// contains one (jdbc.go, jdbc_sink.go), so a placeholder in s is one migrate
// put there. The replacement is one pass, so a reference whose name happens
// to contain a placeholder is not replaced again.
func withPlaceholders(s string, refs map[string]Value) Value {
	phs := slices.Sorted(maps.Keys(refs))
	pairs := make([]string, 0, 2*len(phs))
	for _, ph := range phs {
		pairs = append(pairs, ph, refs[ph].text)
	}
	return Value{text: strings.NewReplacer(pairs...).Replace(Literal(s).text)}
}

// LiteralText is the text Conduit reads for a setting's file text s when s
// holds no reference: each "$$" is one "$". ok is false when s holds a
// reference (a "$" that is not half of "$$"), whose value is not known until
// the pipeline starts. Code that reads a written setting back as a value (a
// topic for the SMT translators, a group name for the report) uses it, so a
// literal is neither escaped twice nor mistaken for its file text.
func LiteralText(s string) (text string, ok bool) {
	if !strings.Contains(s, "$") {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '$' {
			if i+1 >= len(s) || s[i+1] != '$' {
				return "", false
			}
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String(), true
}
