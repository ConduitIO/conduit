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

package cutover

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Debezium compiles each entry of a table or schema list with java.util.regex
// (Pattern.CASE_INSENSITIVE) and selects a name when the whole name matches.
// Go's regexp (RE2) reads many patterns differently: `[a-z&&[^b]]` is an
// intersection in Java and an odd union in RE2, `[a[i]]` is a union in Java,
// `\s` has a different member set, `.` excludes different characters. A
// pattern that means something else here than in Debezium makes ResolveTables
// drop a table Debezium captures (invariant 3).
//
// So the pattern is never handed to regexp as written. translatePattern reads
// it against an allowlist of syntax whose meaning is the same in both engines,
// and emits an RE2 expression that spells that meaning out (ASCII-only case
// folding, Java's line terminators for the dot, ASCII \d and \w). Anything
// outside the allowlist is refused with a coded error instead of being passed
// on, so a construct nobody has compared is never approximated.
//
// The allowlist:
//
//   - literal characters, and a backslash before punctuation (`\.`, `\-`);
//   - `.`;
//   - `\d` `\D` `\w` `\W`;
//   - bracket classes of literals, escaped punctuation, `\d` `\w` and a-z
//     ranges, optionally negated with a leading `^`;
//   - groups `(...)` and `(?:...)`, and `(?i)` / `(?i:...)`, which change
//     nothing because every entry is already case-insensitive;
//   - alternation `|`;
//   - the quantifiers `*` `+` `?` `{n}` `{n,}` `{n,m}`, greedy or lazy. A
//     list entry cannot carry `{n,}` or `{n,m}`: Debezium splits the list at
//     every comma, and the fragments (`a{1`, `3}`) are refused.
//
// Everything else is refused: nested classes and `&&`, POSIX `[:alpha:]`,
// `\p{...}` and `\P{...}` (including `\p{javaLowerCase}`), `\Q...\E`,
// lookahead and lookbehind, backreferences, atomic groups, possessive
// quantifiers, named groups, any flag but `(?i)`, `^` and `$`, `\b`, `\s`,
// `\h`, `\R`, `\X`, `\t`-style and `\x`/`\u` escapes.

// patternRefusedError is a pattern this command will not translate: what it uses,
// and how to say the same thing in the accepted syntax.
type patternRefusedError struct {
	construct string
	fix       string
}

func (r *patternRefusedError) Error() string { return r.construct }

func refuse(construct, fix string) *patternRefusedError { return &patternRefusedError{construct, fix} }

// acceptedPatternSyntax is shown to the operator with every refusal.
const acceptedPatternSyntax = "Accepted: literal characters, \\. style escapes of punctuation, ., \\d \\D \\w \\W, [...] classes of literals and a-z ranges (optionally with a leading ^), (...) and (?:...) groups, |, and the quantifiers * + ? {n} (greedy or lazy). {n,} and {n,m} cannot appear in a list entry: Debezium splits the list at every comma, so the pattern shown may be a fragment of what was written."

const maxRune = 0x10FFFF

var countedRepeat = regexp.MustCompile(`^\{[0-9]+(,[0-9]*)?\}`)

type rng struct{ lo, hi rune }

type patternTranslator struct {
	s []rune
	i int
}

// translatePattern returns the RE2 expression with the meaning p has in
// Java, or a *patternRefusedError.
func translatePattern(p string) (string, *patternRefusedError) {
	if !utf8.ValidString(p) {
		return "", refuse("bytes that are not valid UTF-8", "Spell the name with valid UTF-8 characters.")
	}
	t := &patternTranslator{s: []rune(p)}
	return t.alternation(0)
}

// alternation reads up to the end of the pattern, or, inside a group, up to
// the group's closing parenthesis, which it leaves unread for the caller.
func (t *patternTranslator) alternation(depth int) (string, *patternRefusedError) {
	var out strings.Builder
	hasAtom := false    // a quantifier may follow
	quantified := false // the last item was a quantifier
	for t.i < len(t.s) {
		c := t.s[t.i]
		switch c {
		case '|':
			out.WriteByte('|')
			t.i++
			hasAtom, quantified = false, false
			continue
		case ')':
			// Invariant 3: an unbalanced ")" would end the pattern early and
			// silently shorten it, or let it break out of the anchors.
			// guard: cutover-pattern-standalone tests=^TestCompilePatterns_CannotEscapeTheAnchors$
			if depth == 0 {
				return "", refuse("an unbalanced closing parenthesis", `Escape a literal parenthesis as \) and balance the others.`)
			}
			return out.String(), nil
		case '*', '+', '?', '{':
			if quantified {
				return "", refuse("stacked quantifiers", "Use one quantifier per item, or group the item: (a*)*.")
			}
			if !hasAtom {
				return "", refuse("a quantifier with nothing to repeat", `Escape a literal as \`+string(c)+`.`)
			}
			q, r := t.quantifier()
			if r != nil {
				return "", r
			}
			out.WriteString(q)
			hasAtom, quantified = false, true
			continue
		}
		piece, noop, r := t.atom(depth)
		if r != nil {
			return "", r
		}
		out.WriteString(piece)
		if noop {
			hasAtom, quantified = false, false
			continue
		}
		hasAtom, quantified = true, false
	}
	if depth > 0 {
		return "", refuse("an unterminated group", `Close every ( with ), or escape a literal one as \(.`)
	}
	return out.String(), nil
}

// quantifier reads one quantifier at t.i and its lazy suffix.
func (t *patternTranslator) quantifier() (string, *patternRefusedError) {
	var q string
	if c := t.s[t.i]; c == '{' {
		m := countedRepeat.FindString(string(t.s[t.i:]))
		if m == "" {
			return "", refuse("a { that is not a counted repetition", `Write {n}, or escape a literal brace as \{. If the list has {n,} or {n,m}, Debezium splits it at that comma too, so this is a fragment: repeat the atom instead (aa? for a{1,2}).`)
		}
		q = m
		t.i += utf8.RuneCountInString(m)
		if inner := strings.Split(strings.Trim(m, "{}"), ","); len(inner) == 2 && inner[1] != "" {
			lo, _ := strconv.Atoi(inner[0])
			hi, _ := strconv.Atoi(inner[1])
			if lo > hi {
				return "", refuse("a counted repetition whose minimum exceeds its maximum", "Write {n,m} with n <= m.")
			}
		}
	} else {
		q = string(c)
		t.i++
	}
	if t.i < len(t.s) {
		switch t.s[t.i] {
		case '?':
			q += "?"
			t.i++
		case '+':
			return "", refuse("a possessive quantifier ("+q+"+)", "RE2 has no possessive quantifiers, and one can exclude names the greedy form matches. Use the greedy quantifier (a*+ becomes a*) only if nothing after it needs the same characters, or list the tables explicitly.")
		}
	}
	return q, nil
}

// atom reads one item. noop is true for a construct that changes nothing.
func (t *patternTranslator) atom(depth int) (piece string, noop bool, r *patternRefusedError) {
	c := t.s[t.i]
	switch c {
	case '(':
		return t.group(depth)
	case '[':
		t.i++
		p, r := t.class()
		return p, false, r
	case '\\':
		t.i++
		p, r := t.escape()
		return p, false, r
	case '.':
		t.i++
		// Java's dot excludes every line terminator, RE2's only \n.
		return `[^\n\r\x{85}\x{2028}\x{2029}]`, false, nil
	case '^', '$':
		return "", false, refuse("an anchor ("+string(c)+")", "Remove it: the pattern already has to match the whole name.")
	}
	t.i++
	return literal(c), false, nil
}

// group reads ( at t.i.
func (t *patternTranslator) group(depth int) (string, bool, *patternRefusedError) {
	t.i++ // (
	if t.i < len(t.s) && t.s[t.i] == '?' {
		rest := string(t.s[t.i:])
		switch {
		case strings.HasPrefix(rest, "?:"):
			t.i += 2
		case strings.HasPrefix(rest, "?i)"):
			t.i += 3
			return "", true, nil
		case strings.HasPrefix(rest, "?i:"):
			t.i += 3
		case strings.HasPrefix(rest, "?=") || strings.HasPrefix(rest, "?!"):
			return "", false, refuse("a lookahead ((?= or (?!)", "Remove it and state the names positively, or list the tables explicitly.")
		case strings.HasPrefix(rest, "?<=") || strings.HasPrefix(rest, "?<!"):
			return "", false, refuse("a lookbehind ((?<= or (?<!)", "Remove it and state the names positively, or list the tables explicitly.")
		case strings.HasPrefix(rest, "?>"):
			return "", false, refuse("an atomic group ((?>)", "Use a plain group (?:...).")
		case strings.HasPrefix(rest, "?<") || strings.HasPrefix(rest, "?P<"):
			return "", false, refuse("a named group", "Use a plain group (...) or (?:...).")
		default:
			return "", false, refuse("an embedded flag or group modifier other than (?i)", "Every entry is already case-insensitive. A case-sensitive part ((?-i:...)), (?s), (?m), (?x), (?u) or (?d) cannot be translated; spell the names out, or list the tables explicitly.")
		}
	}
	inner, r := t.alternation(depth + 1)
	if r != nil {
		return "", false, r
	}
	t.i++ // the ) alternation left unread
	return "(?:" + inner + ")", false, nil
}

// escape reads what follows a backslash outside a class.
func (t *patternTranslator) escape() (string, *patternRefusedError) {
	if t.i >= len(t.s) {
		return "", refuse("a trailing backslash", `Escape it as \\.`)
	}
	e := t.s[t.i]
	t.i++
	if rs, neg, ok := predefined(e); ok {
		return emitClass(rs, neg), nil
	}
	if isEscapablePunct(e) {
		return literal(e), nil
	}
	return "", escapeRefusal(e)
}

var (
	errNestedClass  = refuse("a nested [ inside a class (Java union, or POSIX [:alpha:])", `Java reads [a[b]] as a union and RE2 reads it differently. Write one flat class ([ab]), or escape a literal [ as \[.`)
	errIntersection = refuse("&& inside a class (Java intersection)", "RE2 has no intersection. State the allowed characters directly ([ac-z] instead of [a-z&&[^b]]), or use a (?:x|y) alternation, or list the tables explicitly.")
	errTrailingBack = refuse("a trailing backslash", `Escape it as \\.`)
)

// class reads a bracket expression after its [.
func (t *patternTranslator) class() (string, *patternRefusedError) {
	neg := false
	if t.i < len(t.s) && t.s[t.i] == '^' {
		neg = true
		t.i++
	}
	var set []rng
	for {
		if t.i >= len(t.s) {
			return "", refuse("an unterminated [ class", `Close it with ], or escape a literal [ as \[.`)
		}
		if t.s[t.i] == ']' && len(set) > 0 {
			t.i++
			return emitClass(set, neg), nil
		}
		item, r := t.classItem(len(set) == 0)
		if r != nil {
			return "", r
		}
		set = append(set, item...)
	}
}

// classItem reads one member of a class: a character, an escaped punctuation
// character, \d \D \w \W, or a range of two characters.
func (t *patternTranslator) classItem(first bool) ([]rng, *patternRefusedError) {
	c := t.s[t.i]
	t.i++
	switch {
	case c == '[':
		return nil, errNestedClass
	case c == '&' && t.peek() == '&':
		return nil, errIntersection
	case c == ']': // only reachable first: a later ] closes the class
		return nil, refuse("an empty class or a ] first in a class", `Escape a literal ] as \].`)
	case c == '-':
		if first || t.peek() == ']' {
			return []rng{{'-', '-'}}, nil
		}
		return nil, refuse("a - that is not a plain range operator", `Write a range between two single characters (a-z), put the - first or last, or escape it as \-.`)
	case c == '\\':
		rs, lit, r := t.classEscape()
		if r != nil || rs != nil {
			return rs, r
		}
		c = lit
	}
	if t.peek() != '-' || t.peekAt(1) == ']' || t.peekAt(1) == 0 {
		return []rng{{c, c}}, nil
	}
	t.i++ // -
	h, r := t.rangeEnd()
	if r != nil {
		return nil, r
	}
	if h < c {
		return nil, refuse("a class range whose end precedes its start", "Write the range in ascending order.")
	}
	return []rng{{c, h}}, nil
}

// classEscape reads what follows a backslash inside a class: the members of
// \d \D \w \W, or one escaped punctuation character.
func (t *patternTranslator) classEscape() (rs []rng, lit rune, r *patternRefusedError) {
	e, ok := t.next()
	if !ok {
		return nil, 0, errTrailingBack
	}
	if rs, neg, ok := predefined(e); ok {
		if neg {
			rs = complement(rs)
		}
		if t.peek() == '-' && t.peekAt(1) != ']' && t.peekAt(1) != 0 {
			return nil, 0, refuse("a range that starts at a \\d or \\w class", "Write the range between single characters.")
		}
		return rs, 0, nil
	}
	if !isEscapablePunct(e) {
		return nil, 0, escapeRefusal(e)
	}
	return nil, e, nil
}

// rangeEnd reads the character after a range's hyphen.
func (t *patternTranslator) rangeEnd() (rune, *patternRefusedError) {
	h, _ := t.next()
	switch {
	case h == '[':
		return 0, errNestedClass
	case h == '&' && t.peek() == '&':
		return 0, errIntersection
	case h == '\\':
		e, ok := t.next()
		if !ok {
			return 0, errTrailingBack
		}
		if !isEscapablePunct(e) {
			return 0, escapeRefusal(e)
		}
		return e, nil
	}
	return h, nil
}

// next reads one rune.
func (t *patternTranslator) next() (rune, bool) {
	if t.i >= len(t.s) {
		return 0, false
	}
	t.i++
	return t.s[t.i-1], true
}

// peek and peekAt look ahead without reading; 0 means the end of the pattern.
func (t *patternTranslator) peek() rune { return t.peekAt(0) }

func (t *patternTranslator) peekAt(n int) rune {
	if t.i+n >= len(t.s) {
		return 0
	}
	return t.s[t.i+n]
}

// predefined returns the members of \d and \w, which are ASCII-only in Java
// (without UNICODE_CHARACTER_CLASS) and in RE2, and whether the escape is the
// negated form.
func predefined(e rune) (rs []rng, neg, ok bool) {
	switch e {
	case 'd':
		return []rng{{'0', '9'}}, false, true
	case 'D':
		return []rng{{'0', '9'}}, true, true
	case 'w':
		return []rng{{'0', '9'}, {'A', 'Z'}, {'_', '_'}, {'a', 'z'}}, false, true
	case 'W':
		return []rng{{'0', '9'}, {'A', 'Z'}, {'_', '_'}, {'a', 'z'}}, true, true
	}
	return nil, false, false
}

// isEscapablePunct reports whether a backslash before r is a plain literal in
// both engines: Java allows it before any non-alphabetic character, RE2 before
// any ASCII punctuation.
func isEscapablePunct(r rune) bool {
	if r == ' ' {
		return true
	}
	alnum := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	return r > ' ' && r < 0x7f && !alnum
}

func escapeRefusal(e rune) *patternRefusedError {
	esc := `\` + string(e)
	switch e {
	case 'p', 'P':
		return refuse(esc+"{...} (a Unicode, POSIX or java.lang.Character class such as \\p{javaLowerCase})", "Java's \\p classes (javaLowerCase, IsAlphabetic, Lower, Alpha, ...) are defined by Java's Character methods and not by RE2's tables. Spell the characters out in a class ([a-z]), or list the tables explicitly.")
	case 'Q', 'E':
		return refuse("\\Q...\\E quoting", `Escape each punctuation character with a backslash instead: \Qa.b\E becomes a\.b.`)
	case 'b', 'B', 'A', 'z', 'Z', 'G':
		return refuse("the boundary "+esc, "Remove it: the pattern already has to match the whole name.")
	case 's', 'S':
		return refuse(esc+" (Java's whitespace set differs from RE2's)", `Spell the characters out, for example [ \t] with literal characters; table names rarely need it.`)
	case 'h', 'H', 'v', 'V', 'R', 'X':
		return refuse(esc+" (a Java-only class)", "Spell the characters out in a class, or list the tables explicitly.")
	case 'k':
		return refuse("a named backreference", "Remove the backreference and repeat the sub-pattern, or list the tables explicitly.")
	case 't', 'n', 'r', 'f', 'a', 'e', 'x', 'u', 'c':
		return refuse("the character escape "+esc, "Write the character itself instead of the escape.")
	}
	if e >= '0' && e <= '9' {
		return refuse("a backreference or octal escape ("+esc+")", "Remove the backreference and repeat the sub-pattern, or list the tables explicitly.")
	}
	return refuse("the escape "+esc+", which has no identical meaning in RE2", "Escape only punctuation with a backslash, or list the tables explicitly.")
}

// literal spells one character in RE2, folding ASCII case the way Java's
// CASE_INSENSITIVE does (ASCII only, no UNICODE_CASE).
func literal(c rune) string {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		lo, up := c|0x20, c&^0x20
		return "[" + string(up) + string(lo) + "]"
	}
	return regexp.QuoteMeta(string(c))
}

// emitClass spells a class with ASCII case folding applied before the
// negation, as Java does: [^b] excludes both b and B and nothing else.
func emitClass(set []rng, neg bool) string {
	set = foldASCII(set)
	var b strings.Builder
	b.WriteByte('[')
	if neg {
		b.WriteByte('^')
	}
	for _, r := range set {
		if r.lo == r.hi {
			fmt.Fprintf(&b, `\x{%X}`, r.lo)
			continue
		}
		fmt.Fprintf(&b, `\x{%X}-\x{%X}`, r.lo, r.hi)
	}
	b.WriteByte(']')
	return b.String()
}

// foldASCII adds the other-case counterpart of every ASCII letter in set.
func foldASCII(set []rng) []rng {
	out := append([]rng(nil), set...)
	for _, r := range set {
		if lo, hi := max(r.lo, 'A'), min(r.hi, 'Z'); lo <= hi {
			out = append(out, rng{lo + 32, hi + 32})
		}
		if lo, hi := max(r.lo, 'a'), min(r.hi, 'z'); lo <= hi {
			out = append(out, rng{lo - 32, hi - 32})
		}
	}
	return out
}

// complement returns the runes outside rs.
func complement(rs []rng) []rng {
	sorted := append([]rng(nil), rs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].lo < sorted[j].lo })
	var out []rng
	next := rune(0)
	for _, r := range sorted {
		if r.lo > next {
			out = append(out, rng{next, r.lo - 1})
		}
		if r.hi+1 > next {
			next = r.hi + 1
		}
	}
	if next <= maxRune {
		out = append(out, rng{next, maxRune})
	}
	return out
}
