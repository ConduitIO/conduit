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
	"strings"
)

// This file is the only place a Kafka Connect config value becomes part of
// template source or of a setting. Every translator that puts a value taken
// from the config (a regex, a replacement, a field name, a header name, a
// topic literal, an alias in a message) into emitted text goes through one of
// the three functions below, so the injection surface is one reviewed spot
// and not one escape per translator.
//
// Why: the emitted text is a Go template (a processor condition, the
// destination's topic setting, a field.set value), and the settings are also
// read by the engine's ${VAR} resolver before they reach the processor
// (pkg/foundation/env). A value spliced raw can close its literal and add
// template code (a backtick, a quote, {{ }}), or name an environment variable
// (${NAME}, which the resolver would expand when the operator allowlisted it,
// and rejects as malformed for ${1}).

// Lit returns s as a Go template string literal that evaluates to exactly s,
// for any s (every byte, control characters and bytes that are not UTF-8
// included). The literal is one lexer token, so what it holds can never be
// read as template syntax.
//
// Besides the quote and the backslash, which are written as \" and \\, every
// byte that is not printable ASCII is written as \xNN, and so are the
// characters that could be read as something else in one of the contexts the
// literal travels through: $ (the engine's ${VAR} resolver reads settings
// before the template does, and conditions are not resolved at all, so the
// one spelling that is inert in both has no $ in it), the backtick (the other
// string syntax), and { and } (so no {{ or }} appears anywhere in the text,
// which also keeps TopicPipeline's count of delimiters exact).
func Lit(s string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c > 0x7E || c == '$' || c == '`' || c == '{' || c == '}':
			b.WriteString(`\x`)
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xF])
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// SettingValue returns s as the value of a plain processor or connector
// setting that must reach the processor as exactly s: a $ is written $$, the
// engine's escape for a literal dollar sign, so a field name such as ${HOME}
// is not expanded from the environment and a name such as a$b is not a
// malformed reference. Use it for a value the processor reads as text. A value
// the processor reads as a template goes through Lit (inside a template) or
// TemplateText (message text).
func SettingValue(s string) string { return strings.ReplaceAll(s, "$", "$$") }

// TemplateText returns s as the text of a setting that the processor parses
// as a Go template (the error processor's message), written so it parses to
// the literal text and no action: every { and } that could join another into
// a delimiter is broken up, and $ is written $$ for the engine's resolver. The
// text is for people to read, so it is changed, not escaped: the text of a
// message never reaches a decision.
func TemplateText(s string) string {
	for strings.Contains(s, "{{") {
		s = strings.ReplaceAll(s, "{{", "{ {")
	}
	for strings.Contains(s, "}}") {
		s = strings.ReplaceAll(s, "}}", "} }")
	}
	return SettingValue(s)
}
