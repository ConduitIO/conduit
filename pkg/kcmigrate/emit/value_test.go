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
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/env"
	"pgregory.net/rapid"
)

func TestValue_Constructors(t *testing.T) {
	for _, tc := range []struct {
		v    Value
		want string
	}{
		{Literal("pa$word"), "pa$$word"},
		{Literal("${X}"), "$${X}"},
		{Ref("X"), "${X}"},
		{Concat(Literal("password="), Ref("X")), "password=${X}"},
		{Join([]Value{Literal("a$"), Ref("X")}, " $ "), "a$$ $$ ${X}"},
		// A reference whose name contains a placeholder is not replaced again.
		{withPlaceholders("u=PHA;p=PHB;$", map[string]Value{"PHA": Ref("X_PHB"), "PHB": Ref("Y")}), "u=${X_PHB};p=${Y};$$"},
	} {
		if got := tc.v.String(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

// LiteralText undoes Literal, and refuses text that holds a reference.
func TestLiteralText_Property(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.StringOfN(rapid.SampledFrom([]rune("${}Xa_1")), 0, 16, -1).Draw(t, "s")
		got, ok := LiteralText(Literal(s).String())
		if !ok || got != s {
			t.Fatalf("LiteralText(Literal(%q)) = %q, %v", s, got, ok)
		}
		if got != env.CollapseEscapes(Literal(s).String()) {
			t.Fatalf("LiteralText and env.CollapseEscapes disagree on %q", s)
		}
		if _, ok := LiteralText(Concat(Literal(s), Ref("X")).String()); ok {
			t.Fatalf("text with a reference read as a literal: %q", s)
		}
	})
}
